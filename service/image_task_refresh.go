package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/go-redis/redis/v8"
)

const (
	imageRefreshInterval = 3 * time.Second
	imageRefreshTimeout  = 15 * time.Second
	imageObserverPrefix  = "observe:"
)

var errImageObservationBusy = errors.New("image observation in progress")

type contextualTaskPollingAdaptor interface {
	FetchTaskContext(context.Context, string, string, *model.Task, string) (*http.Response, error)
	ParseTaskResultContext(context.Context, *model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error)
}

type imageRefreshGate struct {
	mu       sync.Mutex
	active   int
	channels map[int]int
	tasks    map[int64]bool
	backoff  map[int]time.Time
}

var observedImages = imageRefreshGate{channels: make(map[int]int), tasks: make(map[int64]bool), backoff: make(map[int]time.Time)}
var imagePolls sync.Map

func (g *imageRefreshGate) acquire(id int64, channel int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active >= 8 || g.channels[channel] >= 2 || g.tasks[id] || time.Now().Before(g.backoff[channel]) {
		return false
	}
	g.active++
	g.channels[channel]++
	g.tasks[id] = true
	return true
}

func imageTaskSnapshot(task *model.Task) bool {
	exec := task.PrivateData.Execution
	return exec != nil && exec.TaskPlugin != nil && exec.TaskPlugin.Key == string(task.Platform) &&
		(exec.RequestPath == "/v1/images/generations" || exec.RequestPath == "/v1/images/edits")
}

func imagePollRedisScript(client *redis.Client, script, key string, args ...any) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client.Eval(ctx, script, []string{key}, args...)
}

// The periodic worker shares only the in-flight lock. Observation cooldowns
// must never prevent it from recording retries or finalizing failed tasks.
func claimImagePoll(ctx context.Context, id int64, opportunistic bool) (func(), error) {
	if observer, busy := imagePolls.LoadOrStore(id, opportunistic); busy {
		if !opportunistic && observer == true {
			return nil, errImageObservationBusy
		}
		return nil, nil
	}
	release := func() { imagePolls.Delete(id) }
	if !common.RedisEnabled {
		return release, nil
	}
	client := common.RDB
	key, owner := fmt.Sprintf("image_task_poll:%d", id), common.GetRandomString(16)
	if opportunistic {
		owner = imageObserverPrefix + owner
	}
	const ttl = 30 * time.Second
	if client != nil {
		acquireCtx, cancel := context.WithTimeout(ctx, time.Second)
		ok, err := client.SetNX(acquireCtx, key, owner, ttl).Result()
		defer cancel()
		if ok {
			done := make(chan struct{})
			// A legacy scheduled query can take longer than an observation.
			go func() {
				ticker := time.NewTicker(ttl / 3)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case <-ticker.C:
						imagePollRedisScript(client, logExportLockRenewScript, key, owner, ttl.Milliseconds())
					}
				}
			}()
			return func() {
				close(done)
				imagePollRedisScript(client, logExportLockReleaseScript, key, owner)
				release()
			}, nil
		}
		if err == nil {
			defer release()
			if !opportunistic {
				holder, err := client.Get(acquireCtx, key).Result()
				// The observer may have released the lock between SETNX and GET.
				if err == redis.Nil || strings.HasPrefix(holder, imageObserverPrefix) {
					return nil, errImageObservationBusy
				}
			}
			return nil, nil
		}
	}
	// Redis unavailable: suppress extra reads, preserve scheduled polling.
	if !opportunistic {
		return release, nil
	}
	release()
	return nil, nil
}

func imageRetryDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return max(imageRefreshInterval, time.Duration(seconds)*time.Second)
	}
	if until, err := http.ParseTime(value); err == nil {
		return max(imageRefreshInterval, until.Sub(now))
	}
	return 30 * time.Second
}

func deferImageRefresh(channel int, retryAfter string) {
	now := time.Now()
	delay := imageRetryDelay(retryAfter, now)
	until := now.Add(delay)
	observedImages.mu.Lock()
	if until.After(observedImages.backoff[channel]) {
		observedImages.backoff[channel] = until
		time.AfterFunc(delay, func() {
			observedImages.mu.Lock()
			defer observedImages.mu.Unlock()
			if observedImages.backoff[channel] == until {
				delete(observedImages.backoff, channel)
			}
		})
	}
	observedImages.mu.Unlock()
	if common.RedisEnabled && common.RDB != nil {
		// Concurrent 429s may extend a cooldown but never shorten it.
		const extend = `if redis.call("PTTL",KEYS[1]) < tonumber(ARGV[1]) then
			return redis.call("PSETEX",KEYS[1],ARGV[1],"1") end return 0`
		imagePollRedisScript(common.RDB, extend, fmt.Sprintf("image_task_backoff:%d", channel), delay.Milliseconds())
	}
}

func (g *imageRefreshGate) release(id int64, channel int) {
	g.mu.Lock()
	g.active--
	g.channels[channel]--
	if g.channels[channel] == 0 {
		delete(g.channels, channel)
	}
	g.mu.Unlock()
	time.AfterFunc(imageRefreshInterval, func() {
		g.mu.Lock()
		delete(g.tasks, id)
		g.mu.Unlock()
	})
}

// RefreshObservedImageTask is called only after the owner's task has been loaded.
// Unobserved tasks, batch adaptors and retry accounting stay on the periodic worker.
func RefreshObservedImageTask(ctx context.Context, task *model.Task) *model.Task {
	if !constant.UpdateTask || GetTaskAdaptorFunc == nil || task == nil || task.ID <= 0 || task.ChannelId <= 0 ||
		task.PrivateData.PollFailures != 0 || !isNonTerminalPollStatus(task.Status) || ctx.Err() != nil {
		return task
	}
	if !imageTaskSnapshot(task) || !observedImages.acquire(task.ID, task.ChannelId) {
		return task
	}
	done := make(chan *model.Task, 1)
	gopool.Go(func() {
		defer observedImages.release(task.ID, task.ChannelId)
		defer close(done)
		// FetchTask may outlive the HTTP reader. Never share its mutable task with the response.
		if current := refreshImageTask(task); current != nil {
			done <- current
		}
	})
	timer := time.NewTimer(800 * time.Millisecond)
	defer timer.Stop()
	select {
	case current := <-done:
		if current != nil {
			return current
		}
	case <-ctx.Done():
	case <-timer.C:
	}
	return task
}

func refreshImageTask(task *model.Task) *model.Task {
	ctx, cancel := context.WithTimeout(context.Background(), imageRefreshTimeout)
	defer cancel()
	ch, err := model.CacheGetChannel(task.ChannelId)
	if err != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
		return nil
	}
	var config struct {
		ImageAsyncEnabled bool `json:"image_async_enabled"`
	}
	if common.Unmarshal(ch.GetOtherSettings().PluginConfig, &config) != nil || !config.ImageAsyncEnabled {
		return nil
	}
	adaptor := GetTaskAdaptorFunc(task.Platform)
	if _, ok := adaptor.(contextualTaskPollingAdaptor); !ok {
		return nil
	}
	if batch, ok := adaptor.(BatchTaskPollingAdaptor); ok && batch.FetchMode() == "batch" {
		return nil
	}
	release, _ := claimImagePoll(ctx, task.ID, true)
	if release == nil {
		return nil
	}
	defer release()
	if common.RedisEnabled {
		// The existing periodic worker remains the fallback when the cache is unavailable.
		redis := common.RDB
		key, owner := fmt.Sprintf("image_task_refresh:%d", task.ID), common.GetRandomString(16)
		checkCtx, finish := context.WithTimeout(ctx, time.Second)
		defer finish()
		backoff, err := redis.Exists(checkCtx, fmt.Sprintf("image_task_backoff:%d", task.ChannelId)).Result()
		if err != nil || backoff > 0 || !redis.SetNX(checkCtx, key, owner, 30*time.Second).Val() {
			return nil
		}
		defer imagePollRedisScript(redis, logExportLockRenewScript, key, owner, imageRefreshInterval.Milliseconds())
	}
	current, exists, err := model.GetTaskForProtocolObservation(ctx, task.UserId, task.Platform, task.TaskID)
	if err != nil || !exists || current.ID != task.ID {
		return nil
	}
	if current.ChannelId != task.ChannelId || current.PrivateData.PollFailures != 0 || !isNonTerminalPollStatus(current.Status) {
		return current
	}
	initTaskPollAdaptor(adaptor, ch)
	start := time.Now()
	err = pollSingleTask(ctx, adaptor, ch, current, true)
	logger.LogDebug(ctx, "image_task_refresh channel=%d duration_ms=%d status=%s", ch.Id, time.Since(start).Milliseconds(), current.Status)
	if err != nil || current.Status != model.TaskStatusSuccess {
		return nil
	}
	// Only publish a persisted result, including when the scheduled worker won the CAS.
	stored, exists, err := model.GetTaskStatusByTaskId(ctx, task.UserId, task.TaskID, task.Platform)
	if err != nil || !exists || stored.ID != task.ID {
		return nil
	}
	return stored
}
