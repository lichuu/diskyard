package job

import (
	"fmt"

	"diskyard/internal/heartbeat"
	"diskyard/internal/system"
)

// A heartbeat tells an outside monitor how a run went: success or failure,
// how long it took, and the error. The senders are internal/heartbeat,
// shared with diskyard's own heartbeat; this file works out where a run
// reports from the job's config and env file.

// HeartbeatTarget works out where a run reports, for other kinds of run
// that share a backup job's heartbeat settings (a cloud mirror's): nil when
// h is nil.
func HeartbeatTarget(h *system.JobHeartbeat, env map[string]string) (*heartbeat.Target, error) {
	return target(h, KindBackup, env)
}

// target works out where a run of kind reports, or nil when it does not
// (no heartbeat, or no verify target). env is the env file's variables.
func target(h *system.JobHeartbeat, kind string, env map[string]string) (*heartbeat.Target, error) {
	if h == nil {
		return nil, nil
	}
	t := &heartbeat.Target{Kind: h.Kind}
	urlVar := h.URLEnv
	switch h.Kind {
	case system.HeartbeatGatus:
		t.Endpoint = h.Endpoint
		if kind == KindVerify {
			if h.VerifyEndpoint == "" {
				return nil, nil
			}
			t.Endpoint = h.VerifyEndpoint
		}
		tok, ok := env[h.TokenEnv]
		if !ok || tok == "" {
			return nil, fmt.Errorf("the env file does not set %s, the Gatus token the heartbeat needs", h.TokenEnv)
		}
		t.Token = tok
	default:
		if kind == KindVerify {
			if h.VerifyURLEnv == "" {
				return nil, nil
			}
			urlVar = h.VerifyURLEnv
		}
	}
	base, ok := env[urlVar]
	if !ok || base == "" {
		return nil, fmt.Errorf("the env file does not set %s, the URL the heartbeat needs", urlVar)
	}
	if err := heartbeat.CheckURL(base); err != nil {
		return nil, fmt.Errorf("%s %v", urlVar, err)
	}
	t.URL = base
	return t, nil
}
