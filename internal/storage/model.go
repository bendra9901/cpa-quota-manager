package storage

import "time"

// State is the account lifecycle state.
type State string

const (
	Active             State = "Active"
	Cooldown5Hour      State = "Cooldown5Hour"
	Cooldown7Day       State = "Cooldown7Day"
	CooldownBoth       State = "CooldownBoth"
	ManuallyDisabled   State = "ManuallyDisabled"
	ExternallyDisabled State = "ExternallyDisabled"
	Error              State = "Error"
	Unknown            State = "Unknown"
)

// Cooldown reports whether the state is one of the quota cooldown states.
func (s State) Cooldown() bool {
	return s == Cooldown5Hour || s == Cooldown7Day || s == CooldownBoth
}

// Owner records who disabled an account. Only OwnerManager may be auto-enabled.
type Owner string

const (
	OwnerNone     Owner = ""
	OwnerManager  Owner = "manager"
	OwnerUser     Owner = "user"
	OwnerExternal Owner = "external"
)

// Pending operations are persisted before the remote change is attempted.
const (
	PendingNone    = ""
	PendingDisable = "disable"
	PendingEnable  = "enable"
)

// Account is the persisted view of one Claude credential. It never holds tokens.
type Account struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	AuthIndex      string `json:"auth_index"`
	Email          string `json:"email,omitempty"`
	Plan           string `json:"plan,omitempty"`
	Present        bool   `json:"present"`
	RemoteDisabled bool   `json:"remote_disabled"`
	RequiresSignIn bool   `json:"requires_sign_in"`

	State     State  `json:"state"`
	PrevState State  `json:"previous_state,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Owner     Owner  `json:"disabled_by,omitempty"`

	PendingOp     string    `json:"pending_op,omitempty"`
	PendingAt     time.Time `json:"-"`
	PendingState  State     `json:"-"`
	Override      bool      `json:"override,omitempty"`
	OverrideUntil time.Time `json:"override_until,omitzero"`

	CooldownStartedAt  time.Time `json:"cooldown_started_at,omitzero"`
	CooldownFiveReset  time.Time `json:"cooldown_five_hour_reset,omitzero"`
	CooldownSevenReset time.Time `json:"cooldown_seven_day_reset,omitzero"`

	FiveUtil      *float64  `json:"five_hour_utilization"`
	FiveReset     time.Time `json:"five_hour_resets_at,omitzero"`
	SevenUtil     *float64  `json:"seven_day_utilization"`
	SevenReset    time.Time `json:"seven_day_resets_at,omitzero"`
	LastCheckAt   time.Time `json:"last_check_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	Failures      int       `json:"consecutive_failures,omitempty"`

	Overrides Overrides `json:"overrides"`
}

// DisplayName is the friendliest identifier available.
func (a Account) DisplayName() string {
	if a.Email != "" {
		return a.Email
	}
	return a.Name
}

// Overrides are per-account settings. nil inherits the global value.
type Overrides struct {
	Monitor        *bool    `json:"monitor,omitempty"`
	FiveThreshold  *float64 `json:"five_hour_threshold,omitempty"`
	SevenThreshold *float64 `json:"seven_day_threshold,omitempty"`
	Mode           *string  `json:"enforcement_mode,omitempty"`
	Release        *string  `json:"cooldown_release,omitempty"`
}

// Empty reports whether everything is inherited.
func (o Overrides) Empty() bool { return o == Overrides{} }

type Snapshot struct {
	AccountID  string    `json:"account_id"`
	At         time.Time `json:"at"`
	FiveUtil   *float64  `json:"five_hour_utilization"`
	FiveReset  time.Time `json:"five_hour_resets_at,omitzero"`
	SevenUtil  *float64  `json:"seven_day_utilization"`
	SevenReset time.Time `json:"seven_day_resets_at,omitzero"`
	State      State     `json:"state"`
	Reason     string    `json:"reason,omitempty"`
}

// Usage counts the tokens of one account, model and price tier. The buckets do
// not overlap: Input leaves out everything that was written to or read from the
// prompt cache.
type Usage struct {
	Hour      time.Time // start of the hour; of the first one in a sum
	AccountID string
	Model     string
	Tier      string // "" for the standard price

	Requests, Input, CacheWrite5m, CacheWrite1h, CacheRead, Output int64
}

func (u Usage) Tokens() int64 {
	return u.Input + u.CacheWrite5m + u.CacheWrite1h + u.CacheRead + u.Output
}

type Transition struct {
	AccountID string    `json:"account_id"`
	At        time.Time `json:"at"`
	From      State     `json:"from"`
	To        State     `json:"to"`
	Reason    string    `json:"reason"`
	Actor     string    `json:"actor"`
}

type Cooldown struct {
	AccountID  string    `json:"account_id"`
	Kind       State     `json:"kind"`
	StartedAt  time.Time `json:"started_at"`
	FiveReset  time.Time `json:"five_hour_reset,omitzero"`
	SevenReset time.Time `json:"seven_day_reset,omitzero"`
	EndedAt    time.Time `json:"ended_at,omitzero"`
	EndReason  string    `json:"end_reason,omitempty"`
}

type Event struct {
	At        time.Time `json:"at"`
	Level     string    `json:"level"`
	Kind      string    `json:"kind"`
	AccountID string    `json:"account_id,omitempty"`
	Message   string    `json:"message"`
}
