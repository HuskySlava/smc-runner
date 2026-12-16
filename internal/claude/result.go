package claude

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Result is what the tool keeps from one step.
type Result struct {
	SessionID         string
	Text              string          // final result text
	Structured        json.RawMessage // set when the step used JSONSchema
	IsError           bool
	Subtype           string // "success", "error_max_turns", ...
	TerminalReason    string
	APIErrorStatus    *int
	CostUSD           float64 // client-side list-price estimate, not a bill
	NumTurns          int
	DurationMS        int64
	Usage             Usage
	PermissionDenials []json.RawMessage
	RateLimit         *RateLimitInfo // last rate_limit_event seen
	Retries           []APIRetry     // system/api_retry events
	GotResult         bool
	KilledForOverage  bool
	ExitCode          int
	Stderr            string
}

type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// RateLimitInfo comes from the `rate_limit_event` stream event. It is not in
// the docs (seen on v2.1.349), so treat every field as best effort.
type RateLimitInfo struct {
	Status         string            `json:"status"` // "allowed" when fine; "rejected" assumed at the limit
	ResetsAt       int64             `json:"resetsAt"`
	RateLimitType  string            `json:"rateLimitType"`
	OverageStatus  string            `json:"overageStatus"`
	IsUsingOverage bool              `json:"isUsingOverage"`
	Windows        map[string]Window `json:"unifiedWindows"`
}

type Window struct {
	Utilization float64 `json:"utilization"` // 0..1
	ResetsAt    int64   `json:"resetsAt"`
	Status      string  `json:"status"`
}

// APIRetry is a documented `system/api_retry` event.
type APIRetry struct {
	Attempt      int    `json:"attempt"`
	MaxRetries   int    `json:"max_retries"`
	RetryDelayMS int64  `json:"retry_delay_ms"`
	ErrorStatus  *int   `json:"error_status"`
	Error        string `json:"error"`
	UsageLimit   *struct {
		ResetsAt      int64  `json:"resets_at"`
		RateLimitType string `json:"rate_limit_type"`
	} `json:"usage_limit"`
}

type event struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`

	// result
	Result            string            `json:"result"`
	Structured        json.RawMessage   `json:"structured_output"`
	IsError           bool              `json:"is_error"`
	TerminalReason    string            `json:"terminal_reason"`
	APIErrorStatus    *int              `json:"api_error_status"`
	TotalCostUSD      float64           `json:"total_cost_usd"`
	NumTurns          int               `json:"num_turns"`
	DurationMS        int64             `json:"duration_ms"`
	Usage             Usage             `json:"usage"`
	PermissionDenials []json.RawMessage `json:"permission_denials"`

	// rate_limit_event
	RateLimitInfo *RateLimitInfo `json:"rate_limit_info"`
}

// apply folds one stream-json line into the result. Unknown or broken lines
// are ignored: the full log keeps them anyway.
func (r *Result) apply(line []byte) {
	var e event
	if json.Unmarshal(line, &e) != nil {
		return
	}
	if e.SessionID != "" {
		r.SessionID = e.SessionID
	}
	switch e.Type {
	case "rate_limit_event":
		if e.RateLimitInfo != nil {
			r.RateLimit = e.RateLimitInfo
		}
	case "system":
		if e.Subtype == "api_retry" {
			var a APIRetry
			if json.Unmarshal(line, &a) == nil {
				r.Retries = append(r.Retries, a)
			}
		}
	case "result":
		r.GotResult = true
		r.Text = e.Result
		r.Structured = e.Structured
		r.IsError = e.IsError
		r.Subtype = e.Subtype
		r.TerminalReason = e.TerminalReason
		r.APIErrorStatus = e.APIErrorStatus
		r.CostUSD = e.TotalCostUSD
		r.NumTurns = e.NumTurns
		r.DurationMS = e.DurationMS
		r.Usage = e.Usage
		r.PermissionDenials = e.PermissionDenials
	}
}

// Decode unmarshals the structured output into v.
func (r *Result) Decode(v any) error {
	if len(r.Structured) == 0 || string(r.Structured) == "null" {
		return fmt.Errorf("no structured output (subtype %q)", r.Subtype)
	}
	return json.Unmarshal(r.Structured, v)
}

// LimitHit reports whether the run stopped on a subscription usage limit,
// and when it resets (zero if unknown). Best effort: the rate_limit_event
// and the result text are not documented contracts.
func (r *Result) LimitHit() (bool, time.Time) {
	for i := len(r.Retries) - 1; i >= 0; i-- {
		if u := r.Retries[i].UsageLimit; u != nil {
			return true, time.Unix(u.ResetsAt, 0)
		}
	}
	if rl := r.RateLimit; rl != nil && rl.Status == "rejected" {
		return true, time.Unix(rl.ResetsAt, 0)
	}
	if r.IsError && strings.Contains(r.Text, "hit your") && strings.Contains(r.Text, "limit") {
		return true, time.Time{}
	}
	return false, time.Time{}
}
