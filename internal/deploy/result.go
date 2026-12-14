// Package deploy defines the machine-readable contract of
// `kontiner apply -f FILE --wait --output json`, which CI integrations such as
// the kontiner-deploy GitHub Action consume. The API-backed apply command
// (KON-2.2) must print Result as JSON on stdout and use these exit codes.
package deploy

import (
	"encoding/json"
	"fmt"
)

// Exit codes of `kontiner apply --wait`.
const (
	ExitSucceeded   = 0 // the operation reached Succeeded
	ExitFailed      = 1 // the operation reached Failed or Aborted; Result printed
	ExitInvalid     = 2 // invalid manifest or usage; nothing was applied
	ExitTimeout     = 3 // --timeout elapsed; the operation keeps running; Result printed
	ExitUnreachable = 4 // could not reach or authenticate to the API
	ExitConflict    = 5 // another operation is in progress on the Box; nothing was applied
)

// Member is the rollout state of one Box member.
type Member struct {
	Kind   string `json:"kind"` // Volume, Workload, Service, Ingress
	Name   string `json:"name"`
	Phase  string `json:"phase"`
	Reason string `json:"reason,omitempty"`
}

// Result is printed by `kontiner apply --wait --output json`.
type Result struct {
	OperationID string   `json:"operationId"`
	Box         string   `json:"box"`
	Revision    int64    `json:"revision,omitempty"`
	Phase       string   `json:"phase"` // operation phase at exit
	Reason      string   `json:"reason,omitempty"`
	Members     []Member `json:"members,omitempty"`
}

// Parse decodes and validates a Result.
func Parse(b []byte) (Result, error) {
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		return Result{}, fmt.Errorf("deploy: apply output is not a result: %w", err)
	}
	if r.OperationID == "" || r.Phase == "" {
		return Result{}, fmt.Errorf("deploy: apply output lacks operationId or phase")
	}
	return r, nil
}
