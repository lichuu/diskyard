package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
)

const (
	DefaultEnvPath         = "/etc/diskyard/diskyard.env"
	DefaultAgentPolicyPath = agent.DefaultPolicyPath
	v1DefaultListen        = "127.0.0.1:8480"
)

// plannedHostSettings are the two files outside the database the migration
// writes: diskyard-web's settings (listen address, HTTPS, cookies, proxies)
// and the root agent's policy (share roots, Samba and NFS files).
type plannedHostSettings struct {
	envTarget         string
	envValues         [][2]string // DISKYARD_* name, value; in file order
	agentPolicyTarget string
	agentPolicy       *agent.Policy
}

func (p *plannedHostSettings) writesEnv() bool {
	return p != nil && p.envTarget != "" && len(p.envValues) > 0
}

func (p *plannedHostSettings) writesAgentPolicy() bool {
	return p != nil && p.agentPolicyTarget != "" && p.agentPolicy != nil
}

// planHostSettings carries V1's listen, tls_cert/tls_key, secure_cookies
// and trusted_proxies into diskyard.env, and V1's share_roots and Samba/NFS
// paths into the agent policy, so the machine answers where it did and
// keeps the shares it had. Only what differs from V2's defaults is written.
func planHostSettings(rep *MigrationReport, plan *migrationPlan, opts Options, cfg v1Config, sysCfg domain.SystemConfig) {
	ps := &plannedHostSettings{envTarget: opts.EnvTarget, agentPolicyTarget: opts.AgentPolicyTarget}
	plan.hostSettings = ps
	envFile := orDefault(ps.envTarget, DefaultEnvPath)
	policyFile := orDefault(ps.agentPolicyTarget, DefaultAgentPolicyPath)

	set := func(name, value, what string) {
		if strings.ContainsAny(value, "\r\n\"'\\$`") {
			rep.BlockingErrors = append(rep.BlockingErrors, fmt.Sprintf("V1 %s %q has characters %s can't hold; change it in V1's config.json first", what, value, envFile))
			rep.Ready = false
			return
		}
		ps.envValues = append(ps.envValues, [2]string{name, value})
		rep.CompatNotes = append(rep.CompatNotes, fmt.Sprintf("V1 %s goes to %s as %s=%s (restart diskyard-web)", what, envFile, name, value))
	}

	if listen := strings.TrimSpace(cfg.Listen); listen != "" && listen != v1DefaultListen {
		// V1 listened on every interface for ":8480"; V2 wants that said.
		if host, port, err := net.SplitHostPort(listen); err == nil && host == "" {
			listen = "0.0.0.0:" + port
		}
		set("DISKYARD_LISTEN", listen, "listen address")
	}
	if cert, key := strings.TrimSpace(cfg.TLSCert), strings.TrimSpace(cfg.TLSKey); cert != "" || key != "" {
		set("DISKYARD_TLS_CERT", cert, "tls_cert")
		set("DISKYARD_TLS_KEY", key, "tls_key")
		rep.Warnings = append(rep.Warnings, "V1 picked up a renewed certificate by itself; V2 reads it when diskyard-web starts. Restart diskyard-web after each renewal (certbot: --deploy-hook \"systemctl restart diskyard-web\").")
	}
	if cfg.SecureCookies != nil && !*cfg.SecureCookies {
		set("DISKYARD_SECURE_COOKIES", "false", "secure_cookies=false")
	}
	var proxies []string
	for _, p := range cfg.TrustedProxies {
		if p = strings.TrimSpace(p); p != "" {
			proxies = append(proxies, p)
		}
	}
	if len(proxies) > 0 {
		set("DISKYARD_TRUSTED_PROXIES", strings.Join(proxies, ","), "trusted_proxies")
	}

	// The root agent enforces its own policy, not the web's settings: V1's
	// share roots must reach it or V1's shares outside /srv and /mnt are
	// refused. Compare with what the agent reads today.
	current, err := agent.LoadPolicy(ps.agentPolicyTarget)
	if err != nil {
		rep.BlockingErrors = append(rep.BlockingErrors, err.Error())
		rep.Ready = false
		return
	}
	// Start from the current policy so what root turned on there stays on.
	want := current
	want.ShareRoots = append([]string(nil), sysCfg.ShareRoots...)
	want.SambaMain = sysCfg.SambaMain
	want.SambaInclude = sysCfg.SambaInclude
	want.NFSExports = sysCfg.NFSExports
	sameRoots := slices.Equal(slices.Sorted(slices.Values(want.ShareRoots)), slices.Sorted(slices.Values(current.ShareRoots)))
	if !sameRoots || want.SambaMain != current.SambaMain || want.SambaInclude != current.SambaInclude || want.NFSExports != current.NFSExports {
		ps.agentPolicy = &want
		rep.CompatNotes = append(rep.CompatNotes, fmt.Sprintf(
			"V1 share roots (%s) and Samba/NFS files go to %s, the root agent's policy (restart diskyardd)",
			strings.Join(want.ShareRoots, ", "), policyFile))
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func applyHostSettings(plan *migrationPlan, res *ApplyResult) error {
	ps := plan.hostSettings
	if ps.writesEnv() {
		old, err := os.ReadFile(ps.envTarget)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read %s: %w", ps.envTarget, err)
		}
		if err := writeAtomic(ps.envTarget, setEnvValues(old, ps.envValues), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", ps.envTarget, err)
		}
		res.EnvWritten = ps.envTarget
	}
	if ps.writesAgentPolicy() {
		data, err := json.MarshalIndent(ps.agentPolicy, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal agent policy: %w", err)
		}
		if err := writeAtomic(ps.agentPolicyTarget, append(data, '\n'), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", ps.agentPolicyTarget, err)
		}
		res.AgentPolicyWritten = ps.agentPolicyTarget
	}
	return nil
}

// setEnvValues sets each NAME=value in an environment file and keeps its
// comments: the line setting NAME, else its commented-out example
// "# NAME=...", is replaced in place; a name with neither is appended.
func setEnvValues(old []byte, values [][2]string) []byte {
	var lines []string
	if len(old) > 0 {
		lines = strings.Split(strings.TrimRight(string(old), "\n"), "\n")
	}
	for _, kv := range values {
		at := -1
		for i, l := range lines {
			t := strings.TrimSpace(l)
			if strings.HasPrefix(t, kv[0]+"=") {
				at = i
				break
			}
			if at < 0 && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(t, "#")), kv[0]+"=") {
				at = i
			}
		}
		line := kv[0] + "=" + kv[1]
		if at >= 0 {
			lines[at] = line
		} else {
			lines = append(lines, line)
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
