package orchestration

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"
)

// SagaConfig defines saga behavior for a pipeline.
type SagaConfig struct {
	Enabled           bool          `yaml:"enabled" json:"enabled"`
	Timeout           time.Duration `yaml:"timeout" json:"timeout"`
	CompensationOrder string        `yaml:"compensation_order" json:"compensation_order"` // "reverse" or "forward"
	TrackCompensation bool          `yaml:"track_compensation" json:"track_compensation"`
}

// CompensationStep defines how to undo a step's effects.
type CompensationStep struct {
	StepName string         `json:"step_name"`
	Type     string         `json:"type"` // step type to run for compensation
	Config   map[string]any `json:"config"`
}

// SagaState tracks the state of a saga execution.
type SagaState struct {
	ID               string            `json:"id"`
	PipelineName     string            `json:"pipeline_name"`
	Status           SagaStatus        `json:"status"`
	Config           SagaConfig        `json:"config"`
	CompletedSteps   []CompletedStep   `json:"completed_steps"`
	CompensatedSteps []CompensatedStep `json:"compensated_steps,omitempty"`
	FailedStep       string            `json:"failed_step,omitempty"`
	FailureError     string            `json:"failure_error,omitempty"`
	StartedAt        time.Time         `json:"started_at"`
	CompletedAt      *time.Time        `json:"completed_at,omitempty"`

	// Keep ordered owned registrations while the saga runs. Build the
	// lookup only when compensation is triggered; successful sagas never
	// need a compensation lookup. Both fields are coordinator-private.
	compensationRegistrations []sagaCompensationRegistration
	compensations             map[string]*CompensationStep
}

type sagaCompensationRegistration struct {
	completedStepName string
	compensation      CompensationStep
}

// SagaStatus represents the current status of a saga.
type SagaStatus string

const (
	SagaRunning      SagaStatus = "running"
	SagaCompensating SagaStatus = "compensating"
	SagaCompensated  SagaStatus = "compensated"
	SagaCompleted    SagaStatus = "completed"
	SagaFailed       SagaStatus = "failed"
)

// CompletedStep records a successfully executed step.
type CompletedStep struct {
	Name        string         `json:"name"`
	Output      map[string]any `json:"output"`
	CompletedAt time.Time      `json:"completed_at"`
}

// CompensatedStep records a compensation that was executed.
type CompensatedStep struct {
	Name          string    `json:"name"`
	CompensatedAt time.Time `json:"compensated_at"`
	Error         string    `json:"error,omitempty"`
}

// CompensationPlan contains the ordered list of compensations to execute.
type CompensationPlan struct {
	SagaID string
	Steps  []CompensationAction
}

// CompensationAction pairs a compensation step definition with the original
// step's output so the compensation logic can reference what was produced.
type CompensationAction struct {
	StepName     string
	Compensation CompensationStep
	StepOutput   map[string]any // original step's output, available to compensation
}

// Coordinator manages saga execution and compensation.
type Coordinator struct {
	logger *slog.Logger
	sagas  map[string]*SagaState
	mu     sync.RWMutex
}

// NewCoordinator creates a new Coordinator with the given logger.
func NewCoordinator(logger *slog.Logger) *Coordinator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Coordinator{
		logger: logger,
		sagas:  make(map[string]*SagaState),
	}
}

// StartSaga begins tracking a new saga execution. Reusing an ID returns a
// detached snapshot of the existing execution; it never resets that execution.
func (c *Coordinator) StartSaga(id, pipelineName string, config SagaConfig) *SagaState {
	state := c.startSagaSnapshot(id, pipelineName, config)
	return &state
}

// Return the detached value by value so callers need not pay for a heap
// allocation when they do not retain the returned snapshot. The actual
// snapshot is still made while the coordinator owns the authoritative lock.
func (c *Coordinator) startSagaSnapshot(id, pipelineName string, config SagaConfig) SagaState {
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.sagas[id]; ok {
		return snapshotSagaValue(existing)
	}

	state := &SagaState{
		ID:             id,
		PipelineName:   pipelineName,
		Status:         SagaRunning,
		Config:         config,
		CompletedSteps: make([]CompletedStep, 0),
		StartedAt:      time.Now(),
	}

	c.sagas[id] = state
	c.logger.Info("Saga started", "saga_id", id, "pipeline", pipelineName)
	return snapshotSagaValue(state)
}

// RecordStepCompleted records a step completion with its output and optional
// compensation config.
func (c *Coordinator) RecordStepCompleted(sagaID string, step CompletedStep, compensation *CompensationStep) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Status != SagaRunning {
		return fmt.Errorf("saga %q is not running (status: %s)", sagaID, state.Status)
	}

	if step.Name == "" {
		return fmt.Errorf("saga %q step name is required", sagaID)
	}
	for _, completed := range state.CompletedSteps {
		if completed.Name == step.Name {
			return fmt.Errorf("saga %q step %q already completed", sagaID, step.Name)
		}
	}
	step.Output = cloneSagaMap(step.Output)
	state.CompletedSteps = append(state.CompletedSteps, step)

	if compensation != nil {
		owned := *compensation
		owned.Config = cloneSagaMap(owned.Config)
		state.compensationRegistrations = append(state.compensationRegistrations, sagaCompensationRegistration{
			completedStepName: step.Name, compensation: owned,
		})
	}

	c.logger.Info("Saga step completed",
		"saga_id", sagaID,
		"step", step.Name,
		"has_compensation", compensation != nil,
	)
	return nil
}

// CompleteSaga marks a saga as successfully completed.
func (c *Coordinator) CompleteSaga(sagaID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Status != SagaRunning {
		return fmt.Errorf("saga %q is not running (status: %s)", sagaID, state.Status)
	}

	now := time.Now()
	state.Status = SagaCompleted
	state.CompletedAt = &now

	c.logger.Info("Saga completed", "saga_id", sagaID, "pipeline", state.PipelineName)
	return nil
}

// TriggerCompensation initiates compensation for a failed saga.
// It returns a CompensationPlan containing the ordered list of compensation
// steps to execute. The order is determined by the saga's CompensationOrder
// config ("reverse" by default, or "forward").
func (c *Coordinator) TriggerCompensation(ctx context.Context, sagaID string, failedStep string, err error) (*CompensationPlan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	_ = ctx // reserved for future use (e.g. deadline propagation)

	state, ok := c.sagas[sagaID]
	if !ok {
		return nil, fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Status != SagaRunning {
		return nil, fmt.Errorf("saga %q is not running (status: %s)", sagaID, state.Status)
	}

	if len(state.compensationRegistrations) > 0 {
		state.compensations = make(map[string]*CompensationStep, len(state.compensationRegistrations))
		for i := range state.compensationRegistrations {
			registration := &state.compensationRegistrations[i]
			state.compensations[registration.completedStepName] = &registration.compensation
		}
	}
	state.compensationRegistrations = nil
	state.Status = SagaCompensating
	state.FailedStep = failedStep
	if err != nil {
		state.FailureError = err.Error()
	}

	c.logger.Info("Saga compensation triggered",
		"saga_id", sagaID,
		"failed_step", failedStep,
		"error", err,
	)

	// Build ordered list of compensation actions. Only include steps that
	// have a registered compensation.
	plan := &CompensationPlan{SagaID: sagaID}

	// Collect steps that have compensations in the order they completed.
	type stepEntry struct {
		name   string
		output map[string]any
		comp   CompensationStep
	}
	var entries []stepEntry

	for _, cs := range state.CompletedSteps {
		comp, hasComp := state.compensations[cs.Name]
		if hasComp {
			entries = append(entries, stepEntry{
				name:   cs.Name,
				output: cloneSagaMap(cs.Output),
				comp:   CompensationStep{StepName: comp.StepName, Type: comp.Type, Config: cloneSagaMap(comp.Config)},
			})
		}
	}

	// Apply ordering.
	switch state.Config.CompensationOrder {
	case "forward":
		// Keep the order as-is (same as completion order).
		for _, e := range entries {
			plan.Steps = append(plan.Steps, CompensationAction{
				StepName:     e.name,
				Compensation: e.comp,
				StepOutput:   e.output,
			})
		}
	default: // "reverse" or unset
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			plan.Steps = append(plan.Steps, CompensationAction{
				StepName:     e.name,
				Compensation: e.comp,
				StepOutput:   e.output,
			})
		}
	}

	return plan, nil
}

// RecordCompensation records the result of executing a single compensation step.
func (c *Coordinator) RecordCompensation(sagaID string, stepName string, compErr error) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Status != SagaCompensating {
		return fmt.Errorf("saga %q is not compensating (status: %s)", sagaID, state.Status)
	}
	if _, planned := state.compensations[stepName]; !planned {
		return fmt.Errorf("saga %q step %q has no planned compensation", sagaID, stepName)
	}
	outcome := ""
	if compErr != nil {
		outcome = compErr.Error()
		if outcome == "" {
			outcome = "compensation failed"
		}
	}
	for _, recorded := range state.CompensatedSteps {
		if recorded.Name != stepName {
			continue
		}
		if recorded.Error == outcome {
			return nil // Exact outcome replay is not additional evidence.
		}
		return fmt.Errorf("saga %q step %q already has a different compensation outcome", sagaID, stepName)
	}
	cs := CompensatedStep{
		Name:          stepName,
		CompensatedAt: time.Now(),
		Error:         outcome,
	}
	state.CompensatedSteps = append(state.CompensatedSteps, cs)

	c.logger.Info("Saga compensation step recorded",
		"saga_id", sagaID,
		"step", stepName,
		"error", compErr,
	)
	return nil
}

// FinishCompensation marks the saga as fully compensated or failed depending
// on whether any compensation step errors occurred.
func (c *Coordinator) FinishCompensation(sagaID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Status != SagaCompensating {
		return fmt.Errorf("saga %q is not compensating (status: %s)", sagaID, state.Status)
	}
	seen := make(map[string]bool, len(state.CompensatedSteps))
	hasError := false
	for _, receipt := range state.CompensatedSteps {
		if _, planned := state.compensations[receipt.Name]; !planned || seen[receipt.Name] {
			return fmt.Errorf("saga %q has invalid compensation evidence for step %q", sagaID, receipt.Name)
		}
		seen[receipt.Name] = true
		hasError = hasError || receipt.Error != ""
	}
	if len(seen) != len(state.compensations) {
		return fmt.Errorf("saga %q has incomplete compensation evidence (%d of %d)", sagaID, len(seen), len(state.compensations))
	}

	now := time.Now()
	state.CompletedAt = &now

	if hasError {
		state.Status = SagaFailed
		c.logger.Warn("Saga compensation finished with errors", "saga_id", sagaID)
	} else {
		state.Status = SagaCompensated
		c.logger.Info("Saga fully compensated", "saga_id", sagaID)
	}

	return nil
}

// GetState returns a detached snapshot of the current state of a saga.
func (c *Coordinator) GetState(sagaID string) (*SagaState, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return nil, fmt.Errorf("saga %q not found", sagaID)
	}

	return snapshotSaga(state), nil
}

// ListSagas returns detached snapshots of all active/recent sagas.
func (c *Coordinator) ListSagas() []*SagaState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]*SagaState, 0, len(c.sagas))
	for _, s := range c.sagas {
		result = append(result, snapshotSaga(s))
	}
	return result
}

// IsTimedOut checks whether a saga has exceeded its configured timeout.
func (c *Coordinator) IsTimedOut(sagaID string) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	state, ok := c.sagas[sagaID]
	if !ok {
		return false, fmt.Errorf("saga %q not found", sagaID)
	}

	if state.Config.Timeout <= 0 {
		return false, nil
	}

	return time.Since(state.StartedAt) > state.Config.Timeout, nil
}

// TimeoutSaga marks a running saga as failed due to timeout and returns
// a CompensationPlan so the caller can execute compensations.
func (c *Coordinator) TimeoutSaga(ctx context.Context, sagaID string) (*CompensationPlan, error) {
	c.mu.RLock()
	state, ok := c.sagas[sagaID]
	if !ok {
		c.mu.RUnlock()
		return nil, fmt.Errorf("saga %q not found", sagaID)
	}
	timeout := state.Config.Timeout
	c.mu.RUnlock()

	// TriggerCompensation revalidates the running state under the write lock.
	return c.TriggerCompensation(ctx, sagaID, "", fmt.Errorf("saga timed out after %s", timeout))
}

// Snapshot coordinator-owned lifecycle fields and conventional Workflow data
// containers. Opaque custom Go values in configuration/output must be immutable
// while shared with the coordinator; they are not lifecycle authority.
func snapshotSaga(state *SagaState) *SagaState {
	copy := snapshotSagaValue(state)
	return &copy
}

func snapshotSagaValue(state *SagaState) SagaState {
	copy := *state
	copy.CompletedSteps = slices.Clone(state.CompletedSteps)
	for i := range copy.CompletedSteps {
		copy.CompletedSteps[i].Output = cloneSagaMap(copy.CompletedSteps[i].Output)
	}
	copy.CompensatedSteps = slices.Clone(state.CompensatedSteps)
	if state.CompletedAt != nil {
		completed := *state.CompletedAt
		copy.CompletedAt = &completed
	}
	// The internal plan is not part of the public snapshot.
	copy.compensations = nil
	copy.compensationRegistrations = nil
	return copy
}

// Track conventional collection identity to preserve cycles and Go types
// without serializing values or recursing through opaque pointers/structs.
// Map keys are retained (as Go map identity requires) and must be immutable.
type sagaContainerKey struct {
	typ     reflect.Type
	pointer uintptr
	length  int
}

func cloneSagaMap(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	// Copy the ordinary map directly. Its scalar and opaque immutable leaf
	// values already have detached value semantics, so only conventional
	// mutable collections need reflection or cycle tracking. Seed the root
	// in the memo before the first recursive copy, preserving cycles that
	// point back into this map.
	out := make(map[string]any, len(data))
	var seen map[sagaContainerKey]reflect.Value
	for key, value := range data {
		if value != nil {
			v := reflect.ValueOf(value)
			switch v.Kind() {
			case reflect.Map, reflect.Slice, reflect.Array:
				if seen == nil {
					seen = make(map[sagaContainerKey]reflect.Value)
					root := reflect.ValueOf(data)
					seen[sagaContainerKey{typ: root.Type(), pointer: root.Pointer()}] = reflect.ValueOf(out)
				}
				value = cloneSagaValue(v, seen).Interface()
			}
		}
		out[key] = value
	}
	return out
}

func cloneSagaValue(v reflect.Value, seen map[sagaContainerKey]reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(cloneSagaValue(v.Elem(), seen))
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		key := sagaContainerKey{typ: v.Type(), pointer: v.Pointer()}
		if copy, ok := seen[key]; ok {
			return copy
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		seen[key] = out
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), cloneSagaValue(iter.Value(), seen))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		if v.Len() == 0 {
			return reflect.MakeSlice(v.Type(), 0, 0)
		}
		key := sagaContainerKey{typ: v.Type(), pointer: v.Pointer(), length: v.Len()}
		if copy, ok := seen[key]; ok {
			return copy
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		seen[key] = out
		// Scalar slices (notably byte payloads and named json.RawMessage)
		// can copy in bulk instead of walking each value reflectively.
		switch v.Type().Elem().Kind() {
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String:
			reflect.Copy(out, v)
			return out
		}
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneSagaValue(v.Index(i), seen))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneSagaValue(v.Index(i), seen))
		}
		return out
	default:
		// Intrinsic scalar values are already detached. Custom structs,
		// pointers, channels and functions are opaque caller-owned values.
		return v
	}
}
