package common

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"

	"github.com/google/uuid"
)

const RegistrationDeviceCookie = "new_api_device"

func registrationDeviceSignature(id string) string {
	secret := os.Getenv("COMMUNITY_LOTTERY_SECRET")
	if len(secret) < 32 {
		secret = SessionSecret
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("community-registration-device-v1\n" + id))
	return hex.EncodeToString(mac.Sum(nil))
}

func RegistrationDeviceToken(id string) string {
	return "v1." + id + "." + registrationDeviceSignature(id)
}

func ParseRegistrationDeviceToken(value string) (string, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] != "v1" || len(parts[2]) != 64 {
		return "", false
	}
	id, err := uuid.Parse(parts[1])
	if err != nil || id.Version() != 4 || id.String() != parts[1] {
		return "", false
	}
	actual, err := hex.DecodeString(parts[2])
	if err != nil || hex.EncodeToString(actual) != parts[2] {
		return "", false
	}
	expected, _ := hex.DecodeString(registrationDeviceSignature(parts[1]))
	return parts[1], hmac.Equal(actual, expected)
}
