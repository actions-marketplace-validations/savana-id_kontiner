package instance

import (
	"sync"
	"time"
)

// Event is a correlated record of something that happened to an instance.
type Event struct {
	Time        time.Time `json:"time"`
	Type        string    `json:"type"`
	WorkloadID  string    `json:"workloadID,omitempty"`
	InstanceID  string    `json:"instanceID,omitempty"`
	OperationID string    `json:"operationID,omitempty"`
	Message     string    `json:"message"`
}

// Recorder stores events.
type Recorder interface {
	Record(Event)
}

// MemRecorder is an in-memory, concurrency-safe Recorder.
type MemRecorder struct {
	mu     sync.Mutex
	events []Event
	now    func() time.Time
}

// NewMemRecorder returns an empty in-memory recorder.
func NewMemRecorder() *MemRecorder {
	return &MemRecorder{now: time.Now}
}

// Record stores an event, stamping the time if unset.
func (r *MemRecorder) Record(e Event) {
	if e.Time.IsZero() {
		e.Time = r.now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// Events returns a copy of the recorded events.
func (r *MemRecorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.events))
	copy(out, r.events)
	return out
}

// Reporter emits events pre-filled with correlation IDs for one instance.
type Reporter struct {
	WorkloadID  string
	InstanceID  string
	OperationID string
	Recorder    Recorder
}

// Emit records an event of the given type and message with the reporter's IDs.
func (rp Reporter) Emit(eventType, message string) {
	if rp.Recorder == nil {
		return
	}
	rp.Recorder.Record(Event{
		Type:        eventType,
		WorkloadID:  rp.WorkloadID,
		InstanceID:  rp.InstanceID,
		OperationID: rp.OperationID,
		Message:     message,
	})
}
