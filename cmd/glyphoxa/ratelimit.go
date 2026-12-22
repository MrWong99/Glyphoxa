package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/web"
)

// The Rate Limits' composition (ADR-0069 S2): env parsing, the limiter, and
// the per-address guard in front of every web mount.

// rateLimitConfigFromEnv reads GLYPHOXA_RATE_LIMIT (on|off, default on; forced
// off under GLYPHOXA_DEV_MODE) and GLYPHOXA_RATE_LIMIT_SCALE (a float > 0
// multiplying every rate, default 1). A malformed value fails tight: limiting
// stays on at scale 1, and the returned warnings say why.
func rateLimitConfigFromEnv(getenv func(string) string) (cfg limits.Config, on bool, warnings []string) {
	cfg, on = limits.DefaultConfig(), true
	switch v := strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_RATE_LIMIT"))); v {
	case "", "on", "1", "true", "yes":
	case "off", "0", "false", "no":
		on = false
	default:
		warnings = append(warnings, "GLYPHOXA_RATE_LIMIT="+strconv.Quote(v)+" is neither on nor off; rate limiting stays on")
	}
	if devMode(getenv) {
		on = false
	}
	if raw := strings.TrimSpace(getenv("GLYPHOXA_RATE_LIMIT_SCALE")); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f <= 0 || f != f {
			warnings = append(warnings, "GLYPHOXA_RATE_LIMIT_SCALE="+strconv.Quote(raw)+" is not a number > 0; using 1")
		} else {
			cfg = cfg.Scaled(f)
		}
	}
	return cfg, on, warnings
}

// newRateLimiter builds the process's limiter from the environment and starts
// its idle sweep until ctx ends (the process context). It returns a nil
// limiter when rate limiting is off. m may be nil.
func newRateLimiter(ctx context.Context, log *slog.Logger, m limits.Metrics) (*limits.Limiter, limits.Config) {
	cfg, on, warnings := rateLimitConfigFromEnv(os.Getenv)
	for _, w := range warnings {
		log.Warn("rate limits: " + w)
	}
	if !on {
		log.Info("rate limits: off (GLYPHOXA_RATE_LIMIT=off or GLYPHOXA_DEV_MODE)")
		return nil, cfg
	}
	l := limits.New(cfg, time.Now)
	if m != nil {
		l.SetMetrics(m)
	}
	go l.Run(ctx)
	return l, cfg
}

// limitRecorder counts Rate Limit and Gate refusals (ADR-0069).
type limitRecorder interface {
	limits.Metrics
	limits.GateMetrics
}

// The process recorder counts both; limitMetricsOf would otherwise drop it.
var _ limitRecorder = (*observe.PrometheusRecorder)(nil)

// limitMetricsOf is m's Rate Limit and Gate counters, or nil. A recorder that
// cannot count them is warned about at boot rather than silently dropped: a
// wrapper around the Prometheus recorder would leave both refusal series at
// zero with no other sign.
func limitMetricsOf(m observe.StageRecorder, log *slog.Logger) limitRecorder {
	if m == nil {
		return nil
	}
	lm, ok := m.(limitRecorder)
	if !ok {
		log.Warn("rate limits: the metrics recorder cannot count refusals; glyphoxa_rate_limited_total and glyphoxa_concurrency_refused_total stay at zero",
			"recorder", fmt.Sprintf("%T", m))
		return nil
	}
	return lm
}

// plainMountClass is a plain mount's Rate Limit Class (ADR-0069): the two
// imports are import (they queue embedding work and hold the process-wide
// import slot), the export heavy, everything else by method (zero).
func plainMountClass(pattern string) limits.Class {
	switch pattern {
	case importMountPattern, foundryImportMountPattern:
		return limits.ClassImport
	case exportMountPattern:
		return limits.ClassHeavy
	case browserPlanningCallWSPattern:
		return limits.ClassPaid
	}
	return 0
}

// The two OAuth redirect mounts: the sign-in carve-out (ADR-0015).
const (
	oauthLoginPath    = "/auth/discord/login"
	oauthCallbackPath = "/auth/discord/callback"
)

// guardMountsByAddress puts the per-address guard ([auth.Policy.GuardIP]) in
// front of every mount, before any body is read or session looked up: the
// OAuth redirects at the sign-in rate, the callback also under the
// process-wide bound, everything else at the API rate. Without a limiter
// the mounts are returned as they are.
func guardMountsByAddress(p *auth.Policy, cfg limits.Config, mounts []web.Mount) []web.Mount {
	out := make([]web.Mount, len(mounts))
	for i, m := range mounts {
		var h http.Handler
		switch m.Path {
		case oauthLoginPath:
			h = p.GuardIP(m.Handler, cfg.Auth, nil)
		case oauthCallbackPath:
			global := cfg.AuthGlobal
			h = p.GuardIP(m.Handler, cfg.Auth, &global)
		default:
			h = p.GuardIP(m.Handler, cfg.IP, nil)
		}
		out[i] = web.Mount{Path: m.Path, Handler: h}
	}
	return out
}

// limitedPolicy wires the Rate Limits and the Gate refusal counter into p in
// one call (ADR-0069), so the composition root cannot add one and forget the
// other: either half missing leaves its refusal series at zero with no sign.
func limitedPolicy(p *auth.Policy, l *limits.Limiter, cfg limits.Config, edge auth.EdgeConfig, m limitRecorder) *auth.Policy {
	p = p.WithLimits(l, cfg, edge)
	if m != nil {
		p = p.WithGateMetrics(m)
	}
	return p
}
