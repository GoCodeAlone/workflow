package module

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoCodeAlone/modular"
)

// Standard module name constants
const (
	StateMachineEngineName = "statemachine.engine"
)

// State represents a workflow state
type State struct {
	Name        string         `json:"name" yaml:"name"`
	Description string         `json:"description,omitempty" yaml:"description,omitempty"`
	Data        map[string]any `json:"data,omitempty" yaml:"data,omitempty"`
	IsFinal     bool           `json:"isFinal" yaml:"isFinal"`
	IsError     bool           `json:"isError" yaml:"isError"`
}

// Transition defines a possible state transition
type Transition struct {
	Name          string         `json:"name" yaml:"name"`
	FromState     string         `json:"fromState" yaml:"fromState"`
	ToState       string         `json:"toState" yaml:"toState"`
	Condition     string         `json:"condition,omitempty" yaml:"condition,omitempty"`
	AutoTransform bool           `json:"autoTransform" yaml:"autoTransform"`
	Data          map[string]any `json:"data,omitempty" yaml:"data,omitempty"`
}

// TransitionEvent represents a state transition event
type TransitionEvent struct {
	WorkflowID   string         `json:"workflowId"`
	TransitionID string         `json:"transitionId"`
	FromState    string         `json:"fromState"`
	ToState      string         `json:"toState"`
	Timestamp    time.Time      `json:"timestamp"`
	Data         map[string]any `json:"data,omitempty"`
}

// InstanceID returns the workflow instance ID
// This method is provided for backward compatibility with code that expects an InstanceID field
func (e TransitionEvent) InstanceID() string {
	return e.WorkflowID
}

// TransitionHandler handles workflow state transitions
type TransitionHandler interface {
	HandleTransition(ctx context.Context, event TransitionEvent) error
}

type TransitionTrigger interface {
	TriggerTransition(ctx context.Context, workflowID, transitionName string, data map[string]any) error
}

// WorkflowInstance represents an instance of a state machine workflow
type WorkflowInstance struct {
	ID            string         `json:"id"`
	WorkflowType  string         `json:"workflowType"`
	CurrentState  string         `json:"currentState"`
	PreviousState string         `json:"previousState"`
	Data          map[string]any `json:"data"`
	StartTime     time.Time      `json:"startTime"`
	LastUpdated   time.Time      `json:"lastUpdated"`
	Completed     bool           `json:"completed"`
	Error         string         `json:"error,omitempty"`
}

// StateMachineDefinition defines a state machine workflow
type StateMachineDefinition struct {
	Name         string                 `json:"name" yaml:"name"`
	Description  string                 `json:"description,omitempty" yaml:"description,omitempty"`
	States       map[string]*State      `json:"states" yaml:"states"`
	Transitions  map[string]*Transition `json:"transitions" yaml:"transitions"`
	InitialState string                 `json:"initialState" yaml:"initialState"`
	Data         map[string]any         `json:"data,omitempty" yaml:"data,omitempty"`
}

// StateMachineEngine implements a workflow state machine engine
type StateMachineEngine struct {
	name               string
	namespace          ModuleNamespaceProvider
	definitions        map[string]*StateMachineDefinition
	instances          map[string]*WorkflowInstance
	instancesByType    map[string][]string // workflowType -> []instanceID
	transitionHandler  TransitionHandler
	transitioning      map[string]bool // in-process reservation; guarded by mutex
	uncertain          map[string]bool // persistence outcome requires readback/restart
	unresolvedCount    atomic.Int64
	stopping           atomic.Bool
	lifecycleMu        sync.Mutex // admission and waitgroup ownership, independent of database writer
	shutdownDone       chan struct{}
	mutex              sync.RWMutex
	persistence        *PersistenceStore // optional write-through backend
	authorityStore     *PersistenceStore
	authorityFault     bool
	authorityGraphs    map[string]string
	authorityRevisions map[string]int64
	wg                 sync.WaitGroup // tracks in-flight goroutines
	maxInstances       int            // maximum concurrent workflow instances
	instanceTTL        time.Duration  // TTL for idle workflow instances
}

// NewStateMachineEngine creates a new state machine engine
func NewStateMachineEngine(name string) *StateMachineEngine {
	return NewStateMachineEngineWithNamespace(name, nil)
}

// NewStateMachineEngineWithNamespace creates a new state machine engine with namespace support
func NewStateMachineEngineWithNamespace(name string, namespace ModuleNamespaceProvider) *StateMachineEngine {
	// Default to standard namespace if none provided
	if namespace == nil {
		namespace = NewStandardNamespace("", "")
	}

	// Format the name using the namespace
	formattedName := namespace.FormatName(name)

	return &StateMachineEngine{
		name:            formattedName,
		namespace:       namespace,
		definitions:     make(map[string]*StateMachineDefinition),
		instances:       make(map[string]*WorkflowInstance),
		instancesByType: make(map[string][]string),
		transitioning:   make(map[string]bool),
		uncertain:       make(map[string]bool),
		maxInstances:    1000,
		instanceTTL:     24 * time.Hour,
	}
}

// NewStandardStateMachineEngine creates a state machine engine with the standard name
func NewStandardStateMachineEngine(namespace ModuleNamespaceProvider) *StateMachineEngine {
	return NewStateMachineEngineWithNamespace(StateMachineEngineName, namespace)
}

// Name returns the module name
func (e *StateMachineEngine) Name() string {
	return e.name
}

// Init initializes the state machine engine
func (e *StateMachineEngine) Init(app modular.Application) error {
	return nil
}

// Start starts the state machine engine
func (e *StateMachineEngine) Start(ctx context.Context) error {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.stopping.Load() {
		select {
		case <-e.shutdownDone:
		default:
			return fmt.Errorf("state machine shutdown is still in progress")
		}
		if e.unresolvedCount.Load() > 0 {
			return fmt.Errorf("state machine has unresolved persistence outcomes; reconcile from durable state before restarting")
		}
		e.stopping.Store(false)
		e.shutdownDone = nil
	}
	return nil
}

// Stop refuses new writers, drains accepted work, and never flushes stale
// in-memory snapshots over the durable store. Canonical writers write through
// before publishing state; an uncertain persistence result requires readback.
func (e *StateMachineEngine) Stop(ctx context.Context) error {
	e.lifecycleMu.Lock()
	if !e.stopping.Load() {
		e.stopping.Store(true)
		e.shutdownDone = make(chan struct{})
		done := e.shutdownDone
		go func() {
			e.wg.Wait()
			close(done)
		}()
	}
	done := e.shutdownDone
	e.lifecycleMu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("state machine shutdown did not drain: %w", ctx.Err())
	}
	if unresolved := e.unresolvedCount.Load(); unresolved > 0 {
		return fmt.Errorf("state machine shutdown has %d unresolved persistence outcomes; no shutdown flush attempted", unresolved)
	}
	return nil
}

// SetPersistence sets the optional write-through persistence backend.
func (e *StateMachineEngine) SetPersistence(ps *PersistenceStore) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.persistence == ps {
		return
	}
	if e.authorityStore != nil || (e.persistence != nil && e.persistence.strictEnabled()) {
		e.authorityFault = true
		return
	}
	// A marked legacy attachment cannot be detached to regain memory-only admission.
	if e.persistence != nil {
		if _, err := e.persistence.authorityMode(context.Background()); err != nil {
			e.authorityFault = true
			return
		}
	}
	e.persistence = ps
}

// TrackGoroutine spawns a goroutine tracked by the engine's WaitGroup so
// that Stop() can drain in-flight work before shutdown.
func (e *StateMachineEngine) holdUncertainLocked(id string) {
	if !e.uncertain[id] {
		e.uncertain[id] = true
		e.unresolvedCount.Add(1)
	}
}

func (e *StateMachineEngine) clearUncertainLocked(id string) {
	if e.uncertain[id] {
		delete(e.uncertain, id)
		e.unresolvedCount.Add(-1)
	}
}

func (e *StateMachineEngine) beginWork() error {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.stopping.Load() {
		return fmt.Errorf("state machine is stopping")
	}
	e.wg.Add(1)
	return nil
}

func (e *StateMachineEngine) TrackGoroutine(fn func()) {
	if err := e.beginWork(); err != nil {
		log.Printf("state machine %s: %v; refusing new asynchronous work", e.name, err)
		return
	}
	go func() { defer e.wg.Done(); fn() }()
}

// SetMaxInstances sets the maximum number of concurrent workflow instances.
func (e *StateMachineEngine) SetMaxInstances(n int) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.maxInstances = n
}

// SetInstanceTTL sets the TTL for idle workflow instances.
func (e *StateMachineEngine) SetInstanceTTL(d time.Duration) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.instanceTTL = d
}

// MaxInstances returns the configured maximum number of concurrent instances.
func (e *StateMachineEngine) MaxInstances() int {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	return e.maxInstances
}

// InstanceTTL returns the configured TTL for idle instances.
func (e *StateMachineEngine) InstanceTTL() time.Duration {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	return e.instanceTTL
}

// LoadAllPersistedInstances loads workflow instances from persistence for all
// registered definition types and populates the in-memory maps. Instances that
// already exist in memory are skipped.
func (e *StateMachineEngine) LoadAllPersistedInstances() error {
	if err := e.beginWork(); err != nil {
		return err
	}
	defer e.wg.Done()
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.stopping.Load() {
		return fmt.Errorf("state machine is stopping")
	}
	if len(e.uncertain) > 0 {
		return fmt.Errorf("state machine has unresolved persistence outcomes; fresh reconciliation required")
	}
	strict, err := e.strictModeLocked(context.Background())
	if err != nil {
		return err
	}
	if strict {
		return e.strictLoadLocked(context.Background())
	}
	if e.persistence == nil {
		return nil
	}
	holds, err := e.persistence.LoadPendingWorkflowRecoveryIDs()
	if err != nil {
		return fmt.Errorf("load pending recovery holds: %w", err)
	}
	for _, id := range holds {
		e.holdUncertainLocked(id)
	}

	for defName, def := range e.definitions {
		instances, err := e.persistence.LoadWorkflowInstances(defName)
		if err != nil {
			return fmt.Errorf("failed to load instances for %q: %w", defName, err)
		}

		for _, inst := range instances {
			// Skip instances that already exist in memory
			if _, exists := e.instances[inst.ID]; exists {
				continue
			}

			// Warn if the instance's current state doesn't exist in the definition
			if _, stateExists := def.States[inst.CurrentState]; !stateExists {
				log.Printf("WARNING: Orphaned workflow instance %s has state %q not in current %q definition", inst.ID, inst.CurrentState, defName)
			}

			e.instances[inst.ID] = inst

			if _, ok := e.instancesByType[inst.WorkflowType]; !ok {
				e.instancesByType[inst.WorkflowType] = make([]string, 0)
			}
			e.instancesByType[inst.WorkflowType] = append(e.instancesByType[inst.WorkflowType], inst.ID)
		}
	}

	return nil
}

// GetOrphanedInstances returns workflow instances whose current state does not
// exist in the corresponding state machine definition. This helps operators
// discover instances affected by configuration drift.
func (e *StateMachineEngine) GetOrphanedInstances() []*WorkflowInstance {
	e.mutex.RLock()
	defer e.mutex.RUnlock()

	var orphaned []*WorkflowInstance
	for _, inst := range e.instances {
		def, ok := e.definitions[inst.WorkflowType]
		if !ok {
			// No definition at all — consider it orphaned
			snapshot, err := e.authorityReadCopyLocked(inst)
			if err != nil {
				return nil
			}
			orphaned = append(orphaned, snapshot)
			continue
		}
		if _, stateExists := def.States[inst.CurrentState]; !stateExists {
			snapshot, err := e.authorityReadCopyLocked(inst)
			if err != nil {
				return nil
			}
			orphaned = append(orphaned, snapshot)
		}
	}
	return orphaned
}

// RecoverProcessingInstances finds instances stuck in intermediate processing
// states and re-triggers their transitions so processing can resume after a
// restart. It re-fires the configured preceding edge while retaining the
// canonical processing state and uses a durable recovery receipt when configured.
func (e *StateMachineEngine) RecoverProcessingInstances(ctx context.Context, processingStates []string) int {
	count, err := e.RecoverProcessingInstancesWithError(ctx, processingStates)
	if err != nil {
		log.Printf("state machine recovery: %v", err)
	}
	return count
}

// RecoverProcessingInstancesWithError replays only unchanged, inactive
// processing instances with an exact pending claim before invoking the hook.
// The existing processing state remains authoritative until acknowledgement.
// The caller already runs recovery outside normal startup request handling.
func (e *StateMachineEngine) RecoverProcessingInstancesWithError(ctx context.Context, processingStates []string) (int, error) {
	if err := e.beginWork(); err != nil {
		return 0, err
	}
	defer e.wg.Done()
	e.mutex.Lock()
	strict, modeErr := e.strictModeLocked(ctx)
	e.mutex.Unlock()
	if modeErr != nil {
		return 0, modeErr
	}
	if strict {
		return 0, fmt.Errorf("strict workflow recovery is not qualified")
	}
	stateSet := make(map[string]bool, len(processingStates))
	for _, state := range processingStates {
		stateSet[state] = true
	}
	if len(stateSet) == 0 {
		return 0, nil
	}

	type recoveryItem struct {
		instance          *WorkflowInstance
		current, previous string
		updated           time.Time
		def               *StateMachineDefinition
	}
	e.mutex.RLock()
	var items []recoveryItem
	for _, inst := range e.instances {
		if !inst.Completed && stateSet[inst.CurrentState] && inst.PreviousState != "" && !e.transitioning[inst.ID] {
			items = append(items, recoveryItem{inst, inst.CurrentState, inst.PreviousState, inst.LastUpdated, e.definitions[inst.WorkflowType]})
		}
	}
	e.mutex.RUnlock()

	var errs []error
	recovered := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		err := func() error {
			e.mutex.Lock()
			defer e.mutex.Unlock()
			inst := item.instance
			if e.stopping.Load() {
				return fmt.Errorf("state machine is stopping")
			}
			if e.uncertain[inst.ID] {
				return fmt.Errorf("workflow instance %q has unresolved persistence outcome", inst.ID)
			}
			if e.instances[inst.ID] != inst || e.transitioning[inst.ID] || inst.Completed ||
				inst.CurrentState != item.current || inst.PreviousState != item.previous ||
				!inst.LastUpdated.Equal(item.updated) || e.definitions[inst.WorkflowType] != item.def {
				return nil // moved since observation or already owned
			}
			if item.def == nil {
				return fmt.Errorf("workflow instance %q has no recovery definition", inst.ID)
			}
			transitionName := ""
			for name, transition := range item.def.Transitions {
				if transition.FromState == item.previous && transition.ToState == item.current {
					if transitionName != "" {
						return fmt.Errorf("workflow instance %q has ambiguous recovery transition", inst.ID)
					}
					transitionName = name
				}
			}
			if transitionName == "" {
				return fmt.Errorf("workflow instance %q has no recovery transition", inst.ID)
			}
			// The configured recovery event references the preceding edge but
			// never rewinds canonical processing state. Establish a durable
			// pending claim before any external hook; a failed or uncertain
			// replay remains held across restart.
			strict, modeErr := e.strictModeLocked(ctx)
			if modeErr != nil {
				return modeErr
			}
			if strict {
				return fmt.Errorf("strict workflow recovery is not qualified")
			}
			if e.persistence != nil {
				claimed, err := e.persistence.BeginWorkflowRecovery(ctx, inst)
				if err != nil {
					e.holdUncertainLocked(inst.ID)
					return fmt.Errorf("claim recovery for %q: %w", inst.ID, err)
				}
				if !claimed {
					continued, err := e.resumeCompletedRecoveryLocked(ctx, inst, item.def, item.updated)
					if continued {
						recovered++
					}
					return err
				}
			}
			e.holdUncertainLocked(inst.ID)
			if err := e.triggerTransitionLocked(ctx, inst.ID, transitionName, maps.Clone(inst.Data), transitionRecovery); err != nil {
				return fmt.Errorf("replay processing transition for %q: outcome requires reconciliation: %w", inst.ID, err)
			}
			recovered++
			return nil
		}()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return recovered, errors.Join(errs...)
}

// ProvidesServices returns services provided by this module
func (e *StateMachineEngine) ProvidesServices() []modular.ServiceProvider {
	return []modular.ServiceProvider{
		{
			Name:        e.name,
			Description: "State Machine Engine",
			Instance:    e,
		},
	}
}

// RequiresServices returns services required by this module
func (e *StateMachineEngine) RequiresServices() []modular.ServiceDependency {
	return nil
}

// RegisterDefinition registers a state machine definition
func (e *StateMachineEngine) RegisterDefinition(def *StateMachineDefinition) error {
	if err := e.beginWork(); err != nil {
		return err
	}
	defer e.wg.Done()
	if def.Name == "" {
		return fmt.Errorf("state machine definition must have a name")
	}

	if len(def.States) == 0 {
		return fmt.Errorf("state machine definition must have at least one state")
	}

	if _, ok := def.States[def.InitialState]; !ok {
		return fmt.Errorf("initial state '%s' not found in states definition", def.InitialState)
	}

	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.stopping.Load() {
		return fmt.Errorf("state machine is stopping")
	}
	for id := range e.transitioning {
		if inst := e.instances[id]; inst != nil && inst.WorkflowType == def.Name {
			return fmt.Errorf("workflow definition %q has a transition in progress", def.Name)
		}
	}
	strict, err := e.strictModeLocked(context.Background())
	if err != nil {
		return err
	}
	if strict {
		return e.strictRegisterLocked(context.Background(), def)
	}
	// Snapshot the definition topology; caller-owned pointers cannot mutate
	// active edges or terminality after registration.
	copied := *def
	copied.States = make(map[string]*State, len(def.States))
	for name, state := range def.States {
		if state == nil {
			return fmt.Errorf("workflow state %q is nil", name)
		}
		next := *state
		next.Data = maps.Clone(state.Data)
		copied.States[name] = &next
	}
	copied.Transitions = make(map[string]*Transition, len(def.Transitions))
	for name, transition := range def.Transitions {
		if transition == nil {
			return fmt.Errorf("workflow transition %q is nil", name)
		}
		next := *transition
		next.Data = maps.Clone(transition.Data)
		copied.Transitions[name] = &next
	}
	copied.Data = maps.Clone(def.Data)
	e.definitions[def.Name] = &copied
	return nil
}

// SetTransitionHandler sets the handler for all state transitions
func (e *StateMachineEngine) SetTransitionHandler(handler TransitionHandler) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.transitionHandler = handler
}

// HasTransitionHandler checks if a transition handler is set
func (e *StateMachineEngine) HasTransitionHandler() bool {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	return e.transitionHandler != nil
}

// CreateWorkflow creates a new workflow instance
func (e *StateMachineEngine) CreateWorkflow(
	workflowType string,
	id string,
	initialData map[string]any,
) (*WorkflowInstance, error) {
	if err := e.beginWork(); err != nil {
		return nil, err
	}
	defer e.wg.Done()
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.stopping.Load() {
		return nil, fmt.Errorf("state machine is stopping")
	}
	if e.uncertain[id] {
		return nil, fmt.Errorf("workflow instance %q has unresolved persistence outcome", id)
	}
	if _, exists := e.instances[id]; exists {
		return nil, fmt.Errorf("workflow instance %q already exists", id)
	}
	def, ok := e.definitions[workflowType]
	if !ok {
		return nil, fmt.Errorf("workflow type '%s' not found", workflowType)
	}
	if e.maxInstances > 0 && len(e.instances) >= e.maxInstances {
		return nil, fmt.Errorf("maximum concurrent instances (%d) reached", e.maxInstances)
	}

	strict, err := e.strictModeLocked(context.Background())
	if err != nil {
		return nil, err
	}
	if strict {
		return e.strictCreateLocked(context.Background(), workflowType, id, def, initialData)
	}
	now := time.Now()
	instance := &WorkflowInstance{
		ID: id, WorkflowType: workflowType, CurrentState: def.InitialState,
		StartTime: now, LastUpdated: now, Data: make(map[string]any),
	}
	maps.Copy(instance.Data, initialData)
	if e.persistence != nil {
		if err := e.persistence.CreateWorkflowInstance(instance); err != nil {
			e.holdUncertainLocked(id)
			return nil, fmt.Errorf("persist workflow creation %q: outcome requires reconciliation: %w", id, err)
		}
	}
	e.instances[id] = instance
	e.instancesByType[workflowType] = append(e.instancesByType[workflowType], id)

	return instance, nil
}

// GetInstanceSnapshot returns a locked snapshot of lifecycle fields and a
// detached top-level data map. Nested application values are not deep copied.
func (e *StateMachineEngine) GetInstanceSnapshot(id string) (*WorkflowInstance, error) {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	inst, ok := e.instances[id]
	if !ok {
		return nil, fmt.Errorf("workflow instance %q not found", id)
	}
	return e.authoritySnapshotLocked(inst)
}

func (e *StateMachineEngine) GetAllInstancesSnapshot() ([]*WorkflowInstance, error) {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	instances := make([]*WorkflowInstance, 0, len(e.instances))
	for _, inst := range e.instances {
		snapshot, err := e.authoritySnapshotLocked(inst)
		if err != nil {
			return nil, err
		}
		instances = append(instances, snapshot)
	}
	return instances, nil
}

// GetInstance retrieves a workflow instance by ID
func (e *StateMachineEngine) GetInstance(id string) (*WorkflowInstance, error) {
	e.mutex.RLock()
	defer e.mutex.RUnlock()

	instance, ok := e.instances[id]
	if !ok {
		return nil, fmt.Errorf("workflow instance with ID '%s' not found", id)
	}

	return e.authorityReadCopyLocked(instance)
}

// GetInstancesByType retrieves workflow instances by type
func (e *StateMachineEngine) GetInstancesByType(workflowType string) ([]*WorkflowInstance, error) {
	e.mutex.RLock()
	defer e.mutex.RUnlock()

	ids, ok := e.instancesByType[workflowType]
	if !ok {
		return nil, fmt.Errorf("no instances found for workflow type '%s'", workflowType)
	}

	instances := make([]*WorkflowInstance, 0, len(ids))
	for _, id := range ids {
		if instance, ok := e.instances[id]; ok {
			snapshot, err := e.authorityReadCopyLocked(instance)
			if err != nil {
				return nil, err
			}
			instances = append(instances, snapshot)
		}
	}

	return instances, nil
}

// TriggerTransition attempts to transition a workflow's state
func (e *StateMachineEngine) TriggerTransition(
	ctx context.Context,
	workflowID string,
	transitionName string,
	data map[string]any,
) error {
	// Admit before taking the database writer lock so Stop can honor its deadline.
	if err := e.beginWork(); err != nil {
		return err
	}
	defer e.wg.Done()
	e.mutex.Lock()
	defer e.mutex.Unlock()
	strict, err := e.strictModeLocked(ctx)
	if err != nil {
		return err
	}
	if strict {
		return e.strictTriggerLocked(ctx, workflowID, transitionName, data)
	}
	return e.triggerTransitionLocked(ctx, workflowID, transitionName, data, transitionOrdinary)
}

type stateTransitionMode uint8

const (
	transitionOrdinary stateTransitionMode = iota
	transitionRecovery
	transitionRecoveryContinuation
)

// resumeCompletedRecoveryLocked starts just the eligible outgoing edge of a
// completed recovery receipt, not the already acknowledged predecessor. The
// captured instance/definition/version is rechecked before the durable claim.
func (e *StateMachineEngine) resumeCompletedRecoveryLocked(ctx context.Context, source *WorkflowInstance, def *StateMachineDefinition, updated time.Time) (bool, error) {
	strict, err := e.strictModeLocked(ctx)
	if err != nil {
		return false, err
	}
	if strict {
		return false, fmt.Errorf("strict recovery continuation is not qualified")
	}
	if e.instances[source.ID] != source || source.Completed || e.transitioning[source.ID] ||
		!source.LastUpdated.Equal(updated) || e.definitions[source.WorkflowType] != def {
		return false, nil
	}
	if e.uncertain[source.ID] {
		return false, fmt.Errorf("workflow instance %q has unresolved persistence outcome", source.ID)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	edge := ""
	for name, transition := range def.Transitions {
		if transition.AutoTransform && transition.FromState == source.CurrentState {
			if edge != "" {
				return false, fmt.Errorf("workflow instance %q has ambiguous auto-transform continuation", source.ID)
			}
			edge = name
		}
	}
	if edge == "" {
		return false, nil
	}
	if e.persistence == nil {
		return false, fmt.Errorf("durable recovery continuation requires persistence")
	}
	if err := e.persistence.BeginWorkflowContinuation(ctx, source); err != nil {
		e.holdUncertainLocked(source.ID)
		return false, fmt.Errorf("claim recovery continuation for %q: %w", source.ID, err)
	}
	e.holdUncertainLocked(source.ID)
	if err := e.triggerTransitionLocked(ctx, source.ID, edge, maps.Clone(source.Data), transitionRecoveryContinuation); err != nil {
		return false, fmt.Errorf("recovery continuation for %q: outcome requires reconciliation: %w", source.ID, err)
	}
	return true, nil
}

func (e *StateMachineEngine) triggerTransitionLocked(ctx context.Context, workflowID, transitionName string, data map[string]any, mode stateTransitionMode) error {
	strict, err := e.strictModeLocked(ctx)
	if err != nil {
		return err
	}
	if strict {
		return fmt.Errorf("legacy transition refused by strict authority")
	}
	recovery := mode == transitionRecovery
	claimed := mode != transitionOrdinary
	if e.uncertain[workflowID] && !claimed {
		return fmt.Errorf("workflow instance %q has unresolved persistence outcome", workflowID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	instance, ok := e.instances[workflowID]
	if !ok {
		return fmt.Errorf("workflow instance '%s' not found", workflowID)
	}

	// Find the workflow definition
	def, ok := e.definitions[instance.WorkflowType]
	if !ok {
		return fmt.Errorf("workflow definition '%s' not found", instance.WorkflowType)
	}

	// Find the transition
	transition, ok := def.Transitions[transitionName]
	if !ok {
		return fmt.Errorf("transition '%s' not found in workflow '%s'", transitionName, instance.WorkflowType)
	}

	// Check if the current state matches the transition's from state
	if (!recovery && instance.CurrentState != transition.FromState) || (recovery && (instance.PreviousState != transition.FromState || instance.CurrentState != transition.ToState)) {
		return fmt.Errorf("cannot trigger transition '%s' from state '%s', expected '%s'",
			transitionName, instance.CurrentState, transition.FromState)
	}

	// Reserve the instance before calling a hook outside the engine lock.
	// Another transition on this instance must not run a competing effect.
	if e.transitioning[workflowID] {
		return fmt.Errorf("workflow instance %q already has a transition in progress", workflowID)
	}
	e.transitioning[workflowID] = true
	defer delete(e.transitioning, workflowID)
	oldState := instance.CurrentState
	fromState := oldState
	if recovery {
		fromState = instance.PreviousState
	}
	oldUpdated := instance.LastUpdated
	store := e.persistence

	// Hooks must see the existing state and intended event, and may read the
	// engine. Do not hold its global mutex across a hook.
	now := time.Now()
	event := TransitionEvent{
		WorkflowID: workflowID, TransitionID: transitionName,
		FromState: fromState, ToState: transition.ToState, Timestamp: now, Data: data,
	}
	if handler := e.transitionHandler; handler != nil {
		err := func() error {
			e.mutex.Unlock()
			defer e.mutex.Lock()
			return handler.HandleTransition(ctx, event)
		}()
		if err != nil {
			return fmt.Errorf("transition handler failed: %w", err)
		}
	}
	// Recheck identity and source version before publishing. Configuration or
	// instance replacement while a hook ran cannot commit stale state.
	if e.instances[workflowID] != instance || instance.CurrentState != oldState || !instance.LastUpdated.Equal(oldUpdated) || e.persistence != store || e.definitions[instance.WorkflowType] != def {
		e.holdUncertainLocked(workflowID)
		return fmt.Errorf("workflow instance %q changed during transition; handler outcome may require reconciliation", workflowID)
	}

	// Stage the next state without exposing it until configured persistence
	// acknowledges the write. A handler may already have performed an effect;
	// on storage failure report that uncertainty rather than false success.
	next := *instance
	next.Data = maps.Clone(instance.Data)
	if next.Data == nil {
		next.Data = make(map[string]any)
	}
	next.PreviousState = fromState
	next.CurrentState = transition.ToState
	next.LastUpdated = now
	maps.Copy(next.Data, data)
	if state, ok := def.States[transition.ToState]; ok && state.IsFinal {
		next.Completed = true
		if state.IsError {
			next.Error = "Workflow ended in error state"
		}
	}
	if store != nil {
		var err error
		if claimed {
			err = store.FinishWorkflowRecovery(ctx, instance, &next)
		} else {
			err = store.SaveWorkflowInstance(&next)
		}
		if err != nil {
			e.holdUncertainLocked(workflowID)
			return fmt.Errorf("persist transition %q: handler outcome may require reconciliation: %w", transitionName, err)
		}
	}
	// Do not rewrite immutable identity/time fields on legacy escaped pointers.
	instance.PreviousState = next.PreviousState
	instance.CurrentState = next.CurrentState
	instance.LastUpdated = next.LastUpdated
	instance.Data = next.Data
	instance.Completed = next.Completed
	instance.Error = next.Error
	if claimed {
		e.clearUncertainLocked(workflowID)
	}

	// Check for auto-transform transitions from the new state.
	// If any transition has AutoTransform=true and its FromState matches
	// the current state, fire it asynchronously to continue the pipeline.
	// Use context.Background() because the spawned goroutine outlives the
	// caller (e.g., an HTTP request handler whose context gets cancelled
	// after the response is written).
	if !instance.Completed {
		if claimed && store != nil {
			for _, nextTransition := range def.Transitions {
				if nextTransition.AutoTransform && nextTransition.FromState == instance.CurrentState {
					source, version := instance, instance.LastUpdated
					e.TrackGoroutine(func() {
						e.mutex.Lock()
						defer e.mutex.Unlock()
						if _, err := e.resumeCompletedRecoveryLocked(context.Background(), source, def, version); err != nil {
							log.Printf("state machine recovery continuation: %v", err)
						}
					})
					break
				}
			}
			return nil
		}
		for autoName, autoTrans := range def.Transitions {
			if autoTrans.AutoTransform && autoTrans.FromState == instance.CurrentState {
				autoTransName := autoName
				autoData := make(map[string]any)
				maps.Copy(autoData, instance.Data)
				e.TrackGoroutine(func() {
					_ = e.TriggerTransition(context.Background(), workflowID, autoTransName, autoData)
				})
				break // Only fire one auto-transition per state entry
			}
		}
	}

	return nil
}

// FunctionTransitionHandler is a simple TransitionHandler that executes a function
type FunctionTransitionHandler struct {
	handlerFunc func(ctx context.Context, event TransitionEvent) error
}

// NewFunctionTransitionHandler creates a new function-based transition handler
func NewFunctionTransitionHandler(fn func(ctx context.Context, event TransitionEvent) error) *FunctionTransitionHandler {
	return &FunctionTransitionHandler{
		handlerFunc: fn,
	}
}

// HandleTransition handles a state transition by calling the function
func (h *FunctionTransitionHandler) HandleTransition(ctx context.Context, event TransitionEvent) error {
	return h.handlerFunc(ctx, event)
}

// TransitionListener is a function that gets called when a transition occurs
type TransitionListener func(event TransitionEvent)

// AddTransitionListener registers a function to be called on every transition
func (e *StateMachineEngine) AddTransitionListener(listener TransitionListener) {
	// Create a transition handler that will call our listener
	if !e.HasTransitionHandler() {
		// Create a composite handler if there isn't one already
		e.SetTransitionHandler(NewCompositeTransitionHandler())
	}

	// Get the existing handler and cast to composite if possible
	handler := e.GetTransitionHandler()
	if composite, ok := handler.(*CompositeTransitionHandler); ok {
		// Add our listener adapter to the composite handler
		composite.AddHandler(NewListenerAdapter(listener))
	} else {
		// Create a new composite handler with the existing handler and our listener
		composite := NewCompositeTransitionHandler()
		composite.AddHandler(handler)                      // Add the existing handler
		composite.AddHandler(NewListenerAdapter(listener)) // Add our listener
		e.SetTransitionHandler(composite)
	}
}

// GetTransitionHandler returns the current transition handler
func (e *StateMachineEngine) GetTransitionHandler() TransitionHandler {
	e.mutex.RLock()
	defer e.mutex.RUnlock()
	return e.transitionHandler
}

// AddGlobalTransitionHandler adds a handler for all transitions
func (e *StateMachineEngine) AddGlobalTransitionHandler(handler TransitionHandler) {
	if !e.HasTransitionHandler() {
		// If no handler exists, just set this one
		e.SetTransitionHandler(handler)
		return
	}

	// Get the existing handler
	existingHandler := e.GetTransitionHandler()

	// If it's already a composite, add to it
	if composite, ok := existingHandler.(*CompositeTransitionHandler); ok {
		composite.AddHandler(handler)
	} else {
		// Create a new composite with both handlers
		composite := NewCompositeTransitionHandler()
		composite.AddHandler(existingHandler)
		composite.AddHandler(handler)
		e.SetTransitionHandler(composite)
	}
}

// ListenerAdapter adapts a TransitionListener function to a TransitionHandler
type ListenerAdapter struct {
	listener TransitionListener
}

// NewListenerAdapter creates a new adapter for a transition listener
func NewListenerAdapter(listener TransitionListener) *ListenerAdapter {
	return &ListenerAdapter{
		listener: listener,
	}
}

// HandleTransition implements the TransitionHandler interface
func (a *ListenerAdapter) HandleTransition(ctx context.Context, event TransitionEvent) error {
	// Call the listener function
	a.listener(event)
	// Listeners don't return errors
	return nil
}

// CompositeTransitionHandler combines multiple transition handlers
type CompositeTransitionHandler struct {
	handlers []TransitionHandler
	mutex    sync.RWMutex
}

// NewCompositeTransitionHandler creates a new composite handler
func NewCompositeTransitionHandler() *CompositeTransitionHandler {
	return &CompositeTransitionHandler{
		handlers: make([]TransitionHandler, 0),
	}
}

// AddHandler adds a handler to the composite
func (c *CompositeTransitionHandler) AddHandler(handler TransitionHandler) {
	if handler == nil {
		return
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.handlers = append(c.handlers, handler)
}

// HandleTransition calls all handlers in sequence
func (c *CompositeTransitionHandler) HandleTransition(ctx context.Context, event TransitionEvent) error {
	c.mutex.RLock()
	handlers := make([]TransitionHandler, len(c.handlers))
	copy(handlers, c.handlers)
	c.mutex.RUnlock()

	// Call all handlers in sequence
	for _, handler := range handlers {
		if err := handler.HandleTransition(ctx, event); err != nil {
			return err
		}
	}

	return nil
}

// GetAllInstances returns all workflow instances
func (e *StateMachineEngine) GetAllInstances() ([]*WorkflowInstance, error) {
	e.mutex.RLock()
	defer e.mutex.RUnlock()

	// Create a slice with all instances
	instances := make([]*WorkflowInstance, 0, len(e.instances))
	for _, instance := range e.instances {
		snapshot, err := e.authorityReadCopyLocked(instance)
		if err != nil {
			return nil, err
		}
		instances = append(instances, snapshot)
	}

	return instances, nil
}

// RegisterWorkflow registers a workflow definition
func (e *StateMachineEngine) RegisterWorkflow(def ExternalStateMachineDefinition) error {
	// Convert from the external configuration struct to our internal representation
	internalDef := &StateMachineDefinition{
		Name:         def.ID,
		Description:  def.Description,
		InitialState: def.InitialState,
		States:       make(map[string]*State),
		Transitions:  make(map[string]*Transition),
		Data:         make(map[string]any),
	}

	// Process states
	for stateID, stateConfig := range def.States {
		internalDef.States[stateID] = &State{
			Name:        stateID,
			Description: stateConfig.Description,
			IsFinal:     stateConfig.IsFinal,
			IsError:     stateConfig.IsError,
			Data:        stateConfig.Data,
		}
	}

	// Process transitions
	for transID, transConfig := range def.Transitions {
		internalDef.Transitions[transID] = &Transition{
			Name:          transID,
			FromState:     transConfig.FromState,
			ToState:       transConfig.ToState,
			Condition:     transConfig.Condition,
			AutoTransform: transConfig.AutoTransform,
			Data:          transConfig.Data,
		}
	}

	// Register the definition
	return e.RegisterDefinition(internalDef)
}

// StateMachineStateConfig represents configuration for a state machine state
type StateMachineStateConfig struct {
	ID          string         `json:"id" yaml:"id"`
	Description string         `json:"description,omitempty" yaml:"description,omitempty"`
	IsFinal     bool           `json:"isFinal" yaml:"isFinal"`
	IsError     bool           `json:"isError" yaml:"isError"`
	Data        map[string]any `json:"data,omitempty" yaml:"data,omitempty"`
}

// StateMachineTransitionConfig represents configuration for a state transition
type StateMachineTransitionConfig struct {
	ID            string         `json:"id" yaml:"id"`
	FromState     string         `json:"fromState" yaml:"fromState"`
	ToState       string         `json:"toState" yaml:"toState"`
	Condition     string         `json:"condition,omitempty" yaml:"condition,omitempty"`
	AutoTransform bool           `json:"autoTransform" yaml:"autoTransform"`
	Data          map[string]any `json:"data,omitempty" yaml:"data,omitempty"`
}

// ExternalStateMachineDefinition is used for registering state machines from configuration
type ExternalStateMachineDefinition struct {
	ID           string                                  `json:"id" yaml:"id"`
	Description  string                                  `json:"description,omitempty" yaml:"description,omitempty"`
	InitialState string                                  `json:"initialState" yaml:"initialState"`
	States       map[string]StateMachineStateConfig      `json:"states" yaml:"states"`
	Transitions  map[string]StateMachineTransitionConfig `json:"transitions" yaml:"transitions"`
}
