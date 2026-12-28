package model

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"
)

const studioCodePurpose = "studio_sso_session"

const studioLaunchPurpose = "studio_launch"

type studioGrant struct {
	communityGrant
	ExpectedUser int `json:"expected_user"`
}

func CreateStudioLaunch(identity AuthSessionIdentity, audience string) (string, error) {
	if audience == "" || strings.HasPrefix(identity.SessionID, "pat:") {
		return "", ErrAuthFlowInvalid
	}
	return issueStudioFlow(identity, studioLaunchPurpose, studioGrant{communityGrant{identity, audience, ""}, identity.UserID}, "")
}

func CreateStudioGrant(identity AuthSessionIdentity, origin, challenge string, expectedUser int) (string, error) {
	return createStudioGrant(identity, origin, challenge, expectedUser, "")
}

func CreateStudioGrantFromLaunch(identity AuthSessionIdentity, audience, challenge string, expectedUser int, launch string) (string, error) {
	if !communityOpaque.MatchString(launch) {
		return "", ErrAuthFlowInvalid
	}
	return createStudioGrant(identity, audience, challenge, expectedUser, launch)
}

func createStudioGrant(identity AuthSessionIdentity, origin, challenge string, expectedUser int, launch string) (string, error) {
	if origin == "" || !communityOpaque.MatchString(challenge) || expectedUser != identity.UserID || expectedUser <= 0 || strings.HasPrefix(identity.SessionID, "pat:") {
		return "", ErrAuthFlowInvalid
	}
	return issueStudioFlow(identity, studioCodePurpose, studioGrant{communityGrant{identity, origin, challenge}, expectedUser}, launch)
}

func issueStudioFlow(identity AuthSessionIdentity, purpose string, grant studioGrant, launch string) (string, error) {
	payload, err := json.Marshal(grant)
	if err != nil {
		return "", err
	}
	var code string
	issue := func(tx *gorm.DB) error {
		var err error
		code, _, err = createAuthFlowWithTx(tx, AuthFlowCreate{Purpose: purpose, UserId: identity.UserID, SessionId: identity.SessionID, Payload: string(payload), ExpiresAt: time.Now().Add(2 * time.Minute)})
		return err
	}
	if launch == "" {
		err = DB.Transaction(func(tx *gorm.DB) error {
			if err := ValidateAuthSessionWithTx(tx, identity); err != nil {
				return err
			}
			return issue(tx)
		})
	} else {
		match := AuthFlowMatch{Purpose: studioLaunchPurpose, UserId: identity.UserID, SessionId: identity.SessionID}
		_, err = ConsumeAuthFlowWithAction(launch, match, func(tx *gorm.DB, flow *AuthFlow) error {
			bound, err := validateCommunityGrant(tx, flow, grant.Origin)
			if err != nil {
				return err
			}
			if bound.AuthSessionIdentity != identity {
				return ErrAuthFlowInvalid
			}
			return issue(tx)
		})
	}
	return code, err
}

// Grant consumption and a separate chat session commit together. User and
// source-session locks from validation also serialize per-user session limits.
func ExchangeStudioGrant(code, origin, verifier string, expectedUser int, session *UserSession) (*User, error) {
	if session == nil || expectedUser <= 0 || !communityOpaque.MatchString(code) || !communityVerifier.MatchString(verifier) {
		return nil, ErrAuthFlowInvalid
	}
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	var user User
	var replaced []UserSession
	deadline := userSessionCacheDeadline()
	_, err := ConsumeAuthFlowWithAction(code, AuthFlowMatch{Purpose: studioCodePurpose}, func(tx *gorm.DB, flow *AuthFlow) error {
		grant, err := validateCommunityGrant(tx, flow, origin)
		if err != nil {
			return err
		}
		var studio studioGrant
		if json.Unmarshal([]byte(flow.Payload), &studio) != nil || studio.ExpectedUser != expectedUser || grant.UserID != expectedUser || subtle.ConstantTimeCompare([]byte(grant.Challenge), []byte(challenge)) != 1 {
			return ErrAuthFlowInvalid
		}
		session.UserID = grant.UserID
		session.UserAuthVersion = grant.UserAuthVersion
		replaced, err = createUserSessionWithLimits(tx, session, grant.SessionID)
		if err != nil {
			return err
		}
		return tx.First(&user, expectedUser).Error
	})
	if err != nil {
		return nil, err
	}
	if err := publishUserSessionReplacement(session, replaced, deadline); err != nil {
		_, _ = RevokeUserSession(session.UserID, session.SID, "studio_session_failed")
		return nil, err
	}
	return &user, nil
}
