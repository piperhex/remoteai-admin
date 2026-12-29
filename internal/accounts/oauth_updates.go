package accounts

import (
	"context"
	"errors"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

// A successful OAuth login can include tokens in the legacy HTTP DTO. Only
// announce the public identity here. Account projections have their own ACL.
func oauthUpdate(result object) object {
	if result["status"] != "complete" {
		return object{"status": result["status"], "message": result["message"]}
	}
	account := obj(result["account"])
	return object{"status": "complete", "account": object{"id": account["id"], "email": account["email"]}}
}

func (s *service) watchOAuth(ctx context.Context, user *platform.Principal, id string, embedded bool) (any, time.Duration, error) {
	kind := personalOAuth
	if embedded {
		kind = embeddedOAuth
	}
	return s.watchOAuthKind(ctx, user, id, kind, "oauth")
}

func (s *service) watchOfficialOAuth(ctx context.Context, user *platform.Principal, id string) (any, time.Duration, error) {
	return s.watchOAuthKind(ctx, user, id, officialOAuth, "admin-official-oauth")
}

func (s *service) watchOAuthKind(ctx context.Context, user *platform.Principal, id string, kind oauthKind, topic string) (any, time.Duration, error) {
	if s.deps.Redis == nil {
		return nil, 0, errors.New("no session store")
	}
	session, key, err := s.loadSession(user, id, kind)
	if err != nil {
		return nil, 0, err
	}
	if result := terminal(session); result != nil {
		return oauthUpdate(result), 0, nil
	}
	// Embedded completion is signalled by its HTTP callback. A slow safety
	// check also covers a callback handled by a server predating the stream.
	delay := min(30*time.Second, max(time.Second, time.Until(time.UnixMilli(int64(number(session["expiresAt"]))))))
	if kind != embeddedOAuth {
		delay = time.Duration(oauthPollInterval(session["interval"])) * time.Second
		// Prevent reconnects or multiple instances from exceeding the provider's poll rate.
		allowed, err := s.deps.Redis.SetNX(ctx, key+":poll", "1", delay).Result()
		if err != nil {
			return nil, 0, err
		}
		if allowed {
			result, err := s.oauthPoll(user, id, kind)
			if err != nil {
				return nil, 0, err
			}
			if obj(result)["status"] != "pending" {
				s.deps.Updates.Notify(user.ID, topic)
				return oauthUpdate(obj(result)), 0, nil
			}
		}
	}
	return object{"status": "pending"}, delay, nil
}
