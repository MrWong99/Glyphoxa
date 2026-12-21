package limits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
)

// This file is the Plan Limit half of ADR-0069 (S3): per-Tenant maximums read
// from a Plan's limits bag (ADR-0054), what a Tenant has used, and the
// per-Tenant lock that makes a check exact.

// Resource names a Plan Limit: its value is the limits-bag key.
type Resource string

// The fourteen known Plan Limit keys (ADR-0069, extended by ADR-0076).
const (
	MaxCampaigns       Resource = "max_campaigns"
	MaxAgents          Resource = "max_agents"
	MaxNodes           Resource = "max_nodes"
	MaxMaps            Resource = "max_maps"
	MaxEdges           Resource = "max_edges"
	MaxPins            Resource = "max_pins"
	MaxBoards          Resource = "max_boards"
	MaxPlanningThreads Resource = "max_planning_threads"
	MaxCharacters      Resource = "max_characters"
	MaxGuests          Resource = "max_guests"
	MaxBlobBytes       Resource = "max_blob_bytes"
	MaxTextBytes       Resource = "max_text_bytes"
	MaxHistoryBytes    Resource = "max_history_bytes"
	MaxThemes          Resource = "max_themes"
)

// Resources lists every known key, in table order.
func Resources() []Resource {
	return []Resource{
		MaxCampaigns, MaxAgents, MaxNodes, MaxMaps, MaxEdges, MaxPins, MaxBoards,
		MaxPlanningThreads, MaxCharacters, MaxGuests, MaxBlobBytes, MaxTextBytes, MaxHistoryBytes,
		MaxThemes,
	}
}

// Noun is the plural thing a Resource counts, for refusal messages.
func (r Resource) Noun() string {
	switch r {
	case MaxCampaigns:
		return "campaigns"
	case MaxAgents:
		return "agents"
	case MaxNodes:
		return "knowledge entries"
	case MaxMaps:
		return "maps"
	case MaxEdges:
		return "connections"
	case MaxPins:
		return "map pins"
	case MaxBoards:
		return "boards"
	case MaxPlanningThreads:
		return "planning threads"
	case MaxCharacters:
		return "characters"
	case MaxGuests:
		return "campaign guests"
	case MaxBlobBytes:
		return "of images and audio"
	case MaxTextBytes:
		return "of written text"
	case MaxHistoryBytes:
		return "of imported session history"
	case MaxThemes:
		return "themes"
	}
	return string(r)
}

// Limits is one Tenant's Plan Limits. 0 means unlimited.
type Limits struct {
	Campaigns, Agents, Nodes, Maps, Edges, Pins, Boards int64
	PlanningThreads, Characters, Guests, Themes         int64
	BlobBytes, TextBytes, HistoryBytes                  int64
}

// Of returns the limit for one Resource.
func (l Limits) Of(r Resource) int64 {
	if p := l.field(r); p != nil {
		return *p
	}
	return 0
}

func (l *Limits) field(r Resource) *int64 {
	switch r {
	case MaxCampaigns:
		return &l.Campaigns
	case MaxAgents:
		return &l.Agents
	case MaxNodes:
		return &l.Nodes
	case MaxMaps:
		return &l.Maps
	case MaxEdges:
		return &l.Edges
	case MaxPins:
		return &l.Pins
	case MaxBoards:
		return &l.Boards
	case MaxPlanningThreads:
		return &l.PlanningThreads
	case MaxCharacters:
		return &l.Characters
	case MaxGuests:
		return &l.Guests
	case MaxBlobBytes:
		return &l.BlobBytes
	case MaxTextBytes:
		return &l.TextBytes
	case MaxHistoryBytes:
		return &l.HistoryBytes
	case MaxThemes:
		return &l.Themes
	}
	return nil
}

// BetaDefaults are the ADR-0069 beta limits: an absent key's value, and the
// whole set for a Plan-less Tenant in open Admission Mode.
func BetaDefaults() Limits {
	return Limits{
		Campaigns:       5,
		Agents:          40,
		Nodes:           3000,
		Maps:            40,
		Edges:           20000,
		Pins:            2000,
		Boards:          200,
		PlanningThreads: 200,
		Characters:      100,
		Guests:          25,
		BlobBytes:       256 << 20,
		TextBytes:       32 << 20,
		HistoryBytes:    64 << 20,
		Themes:          10,
	}
}

// ParseLimits reads a Plan's limits bag. An absent key takes def's value, 0
// is unlimited, a null, negative or fractional known key is an error naming
// the key, and unknown keys are ignored (ADR-0054).
func ParseLimits(raw json.RawMessage, def Limits) (Limits, error) {
	out := def
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return out, nil
	}
	var bag map[string]json.RawMessage
	if err := json.Unmarshal(raw, &bag); err != nil {
		return Limits{}, fmt.Errorf("plan limits: not a JSON object: %w", err)
	}
	for _, r := range Resources() {
		v, ok := bag[string(r)]
		if !ok {
			continue
		}
		var f float64
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			// null would decode as 0 = unlimited: an empty catalog value must not
			// silently lift a limit.
			return Limits{}, fmt.Errorf("plan limits: %s must be a number, got null (omit the key for the default, 0 for unlimited)", r)
		}
		if err := json.Unmarshal(v, &f); err != nil {
			return Limits{}, fmt.Errorf("plan limits: %s must be a number", r)
		}
		if f < 0 || f != math.Trunc(f) || f > math.MaxInt64/2 {
			return Limits{}, fmt.Errorf("plan limits: %s must be a non-negative integer, got %s", r, v)
		}
		*out.field(r) = int64(f)
	}
	return out, nil
}

// Resolve picks a Tenant's limits: its Plan's bag (against def) when it has a
// Plan, noPlan otherwise (the beta defaults in open Admission Mode, the zero
// Limits — unlimited — in allowlist mode).
func Resolve(raw json.RawMessage, hasPlan bool, def, noPlan Limits) (Limits, error) {
	if !hasPlan {
		return noPlan, nil
	}
	return ParseLimits(raw, def)
}

// Usage is what a Tenant holds, or what one write adds. Invitations are live
// campaign invitations: they are held to max_guests separately from Guests.
type Usage struct {
	Campaigns, Agents, Nodes, Maps, Edges, Pins, Boards int64
	PlanningThreads, Characters, Guests, Invitations    int64
	Themes                                              int64
	BlobBytes, TextBytes, HistoryBytes                  int64
}

// Add adds n to the field r counts (Guests for max_guests; an invitation
// sets Invitations directly).
func (u *Usage) Add(r Resource, n int64) {
	switch r {
	case MaxCampaigns:
		u.Campaigns += n
	case MaxAgents:
		u.Agents += n
	case MaxNodes:
		u.Nodes += n
	case MaxMaps:
		u.Maps += n
	case MaxEdges:
		u.Edges += n
	case MaxPins:
		u.Pins += n
	case MaxBoards:
		u.Boards += n
	case MaxPlanningThreads:
		u.PlanningThreads += n
	case MaxCharacters:
		u.Characters += n
	case MaxGuests:
		u.Guests += n
	case MaxBlobBytes:
		u.BlobBytes += n
	case MaxTextBytes:
		u.TextBytes += n
	case MaxHistoryBytes:
		u.HistoryBytes += n
	case MaxThemes:
		u.Themes += n
	}
}

// pairs lists each counted field against the Resource that caps it.
func (u Usage) pairs() []struct {
	r Resource
	n int64
} {
	return []struct {
		r Resource
		n int64
	}{
		{MaxCampaigns, u.Campaigns}, {MaxAgents, u.Agents}, {MaxNodes, u.Nodes},
		{MaxMaps, u.Maps}, {MaxEdges, u.Edges}, {MaxPins, u.Pins}, {MaxBoards, u.Boards},
		{MaxPlanningThreads, u.PlanningThreads}, {MaxCharacters, u.Characters},
		{MaxGuests, u.Guests}, {MaxGuests, u.Invitations},
		{MaxThemes, u.Themes},
		{MaxBlobBytes, u.BlobBytes}, {MaxTextBytes, u.TextBytes}, {MaxHistoryBytes, u.HistoryBytes},
	}
}

// The wire spelling of a Plan Limit refusal (ADR-0069): ResourceExhausted with
// these two error-metadata keys. The web matches on them: do not reword.
const (
	// ReasonPlanLimitReached is the Glyphoxa-Error-Reason value.
	ReasonPlanLimitReached = "plan_limit_reached"
	// LimitHeader carries the refused Resource (its limits-bag key).
	LimitHeader = "Glyphoxa-Limit"
)

// ErrLimitReached is what every [ExceededError] is.
var ErrLimitReached = errors.New("plan limit reached")

// ExceededError is a refused write: Resource is the limit, Limit its value,
// Used what the Tenant already holds.
type ExceededError struct {
	Resource    Resource
	Limit, Used int64
}

func (e *ExceededError) Error() string {
	switch e.Resource {
	case MaxBlobBytes, MaxTextBytes, MaxHistoryBytes:
		return fmt.Sprintf("your plan allows %s %s", mib(e.Limit), e.Resource.Noun())
	}
	return fmt.Sprintf("your plan allows %d %s", e.Limit, e.Resource.Noun())
}

// mib renders a byte count in MiB, keeping small values exact.
func mib(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.4g MiB", float64(n)/(1<<20))
}

// Is makes every ExceededError match [ErrLimitReached].
func (e *ExceededError) Is(target error) bool { return target == ErrLimitReached }

// QuotaStore reads a Tenant's Plan limits bag and usage. *storage.Store
// satisfies it.
type QuotaStore interface {
	// TenantPlanLimits returns the active Plan's limits bag; false when the
	// Tenant has no active Plan.
	TenantPlanLimits(ctx context.Context, tenantID uuid.UUID) (json.RawMessage, bool, error)
	// TenantResourceUsage counts what the Tenant holds; History bytes only
	// when withHistory (the import path).
	TenantResourceUsage(ctx context.Context, tenantID uuid.UUID, withHistory bool) (Usage, error)
}

// QuotaMetrics counts Plan Limit refusals (#780). The Prometheus recorder
// satisfies it.
type QuotaMetrics interface {
	// PlanLimitRefused counts one refusal; limit is the limits-bag key.
	PlanLimitRefused(limit string)
}

// Quota enforces the Plan Limits. A nil *Quota allows everything.
type Quota struct {
	store       QuotaStore
	def, noPlan Limits
	locks       *keyLock
	metrics     QuotaMetrics
}

// NewQuota builds the enforcer. def fills keys a Plan's bag leaves out;
// noPlan applies to a Tenant without an active Plan.
func NewQuota(s QuotaStore, def, noPlan Limits) *Quota {
	return &Quota{store: s, def: def, noPlan: noPlan, locks: newKeyLock()}
}

// WithMetrics wires the Plan Limit refusal counter (#780). nil turns it off.
// Returns q for chaining.
func (q *Quota) WithMetrics(m QuotaMetrics) *Quota {
	if q == nil {
		return nil
	}
	q.metrics = m
	return q
}

// For returns a Tenant's limits.
func (q *Quota) For(ctx context.Context, tenantID uuid.UUID) (Limits, error) {
	if q == nil {
		return Limits{}, nil
	}
	raw, hasPlan, err := q.store.TenantPlanLimits(ctx, tenantID)
	if err != nil {
		return Limits{}, fmt.Errorf("plan limits: %w", err)
	}
	return Resolve(raw, hasPlan, q.def, q.noPlan)
}

// Check refuses add when, for any resource it adds to, used+add would exceed
// the limit. A read error is returned as is (callers fail closed).
func (q *Quota) Check(ctx context.Context, tenantID uuid.UUID, add Usage) error {
	if q == nil {
		return nil
	}
	lim, err := q.For(ctx, tenantID)
	if err != nil {
		return err
	}
	relevant := false
	for _, p := range add.pairs() {
		if p.n > 0 && lim.Of(p.r) > 0 {
			relevant = true
			break
		}
	}
	if !relevant {
		return nil
	}
	used, err := q.store.TenantResourceUsage(ctx, tenantID, add.HistoryBytes > 0)
	if err != nil {
		return fmt.Errorf("plan usage: %w", err)
	}
	have := used.pairs()
	for i, p := range add.pairs() {
		max := lim.Of(p.r)
		if p.n <= 0 || max == 0 {
			continue
		}
		if have[i].n+p.n > max {
			if q.metrics != nil {
				q.metrics.PlanLimitRefused(string(p.r))
			}
			return &ExceededError{Resource: p.r, Limit: max, Used: have[i].n}
		}
	}
	return nil
}

// Guard runs run under the Tenant's in-process lock after a passing Check,
// so concurrent writes of one Tenant cannot each pass the check. Exact only
// because the web tier is one pod (ADR-0039).
func (q *Quota) Guard(ctx context.Context, tenantID uuid.UUID, add Usage, run func() error) error {
	if q == nil {
		return run()
	}
	unlock, err := q.locks.lock(ctx, tenantID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := q.Check(ctx, tenantID, add); err != nil {
		return err
	}
	return run()
}
