package module

import (
	"context"
	"fmt"
	"maps"
	"math"
	"time"
	"unicode/utf8"
)

// Accept bounded JSON-compatible values only, without calling caller marshalers.
type strictDataBudget struct{ remaining int }

func (b *strictDataBudget) take(n int) error {
	if n < 0 || n > b.remaining {
		return fmt.Errorf("strict workflow data exceeds bound")
	}
	b.remaining -= n
	return nil
}
func (b *strictDataBudget) clone(v any, depth int) (any, error) {
	if depth > 32 {
		return nil, fmt.Errorf("strict workflow data exceeds nesting bound")
	}
	if err := b.take(16); err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case nil, bool:
		return x, nil
	case string:
		if !utf8.ValidString(x) {
			return nil, fmt.Errorf("strict workflow string is not UTF-8")
		}
		if err := b.take(len(x)); err != nil {
			return nil, err
		}
		return x, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("strict workflow number not finite")
		}
		return x, nil
	case float32:
		return b.clone(float64(x), depth)
	case int:
		return b.clone(int64(x), depth)
	case int8:
		return b.clone(float64(x), depth)
	case int16:
		return b.clone(float64(x), depth)
	case int32:
		return b.clone(float64(x), depth)
	case int64:
		if x < -(1<<53) || x > 1<<53 {
			return nil, fmt.Errorf("strict workflow integer exceeds exact JSON number range")
		}
		return b.clone(float64(x), depth)
	case uint:
		return b.clone(uint64(x), depth)
	case uint8:
		return b.clone(float64(x), depth)
	case uint16:
		return b.clone(float64(x), depth)
	case uint32:
		return b.clone(float64(x), depth)
	case uint64:
		if x > 1<<53 {
			return nil, fmt.Errorf("strict workflow integer exceeds exact JSON number range")
		}
		return b.clone(float64(x), depth)
	case map[string]any:
		if x == nil {
			return map[string]any(nil), nil
		}
		if len(x) > b.remaining/16 {
			return nil, fmt.Errorf("strict workflow object exceeds bound")
		}
		out := make(map[string]any, len(x))
		for k, value := range x {
			if !utf8.ValidString(k) {
				return nil, fmt.Errorf("strict workflow key is not UTF-8")
			}
			if err := b.take(len(k)); err != nil {
				return nil, err
			}
			copied, err := b.clone(value, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = copied
		}
		return out, nil
	case []any:
		if x == nil {
			return []any(nil), nil
		}
		if len(x) > b.remaining/16 {
			return nil, fmt.Errorf("strict workflow array exceeds bound")
		}
		out := make([]any, len(x))
		for i, value := range x {
			copied, err := b.clone(value, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = copied
		}
		return out, nil
	default:
		return nil, fmt.Errorf("strict workflow data must be JSON-compatible")
	}
}
func strictCloneData(data map[string]any) (map[string]any, error) {
	b := strictDataBudget{remaining: 1 << 20}
	v, err := b.clone(data, 0)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}
func strictCopyInstance(inst *WorkflowInstance) (*WorkflowInstance, error) {
	next := *inst
	data, err := strictCloneData(inst.Data)
	if err != nil {
		return nil, err
	}
	next.Data = data
	return &next, nil
}
func strictCopyDefinition(def *StateMachineDefinition) (*StateMachineDefinition, string, error) {
	copied := *def
	var err error
	if len(def.Name) > 256 || len(def.InitialState) > 256 || len(def.States) > 1024 || len(def.Transitions) > 1024 {
		return nil, "", fmt.Errorf("strict workflow graph exceeds bound")
	}
	budget := strictDataBudget{remaining: 1 << 20}
	checkString := func(v string) error {
		if !utf8.ValidString(v) {
			return fmt.Errorf("strict workflow graph string not UTF-8")
		}
		return budget.take(len(v) + 16)
	}
	for _, field := range []string{def.Name, def.Description, def.InitialState} {
		if err := checkString(field); err != nil {
			return nil, "", err
		}
	}
	copyData := func(data map[string]any) (map[string]any, error) {
		v, err := budget.clone(data, 0)
		if err != nil {
			return nil, err
		}
		return v.(map[string]any), nil
	}
	copied.Data, err = copyData(def.Data)
	if err != nil {
		return nil, "", err
	}
	copied.States = make(map[string]*State, len(def.States))
	for name, state := range def.States {
		if state == nil || name == "" || len(name) > 256 || name != state.Name {
			return nil, "", fmt.Errorf("strict workflow state identity invalid")
		}
		for _, field := range []string{name, state.Description} {
			if err := checkString(field); err != nil {
				return nil, "", err
			}
		}
		item := *state
		item.Data, err = copyData(state.Data)
		if err != nil {
			return nil, "", err
		}
		copied.States[name] = &item
	}
	copied.Transitions = make(map[string]*Transition, len(def.Transitions))
	for name, transition := range def.Transitions {
		if transition == nil || name == "" || len(name) > 256 || name != transition.Name || transition.AutoTransform || copied.States[transition.FromState] == nil || copied.States[transition.ToState] == nil ||
			copied.States[transition.FromState].IsFinal {
			return nil, "", fmt.Errorf("strict workflow requires ordinary nonterminal-source edges")
		}
		for _, field := range []string{name, transition.FromState, transition.ToState, transition.Condition} {
			if err := checkString(field); err != nil {
				return nil, "", err
			}
		}
		item := *transition
		item.Data, err = copyData(transition.Data)
		if err != nil {
			return nil, "", err
		}
		copied.Transitions[name] = &item
	}
	if copied.States[copied.InitialState] == nil {
		return nil, "", fmt.Errorf("strict workflow initial state missing")
	}
	digest, err := strictDigest(&copied)
	if err != nil {
		return nil, "", err
	}
	return &copied, digest, nil
}

// The engine mutex guards association with the explicit strict store. Once
// enrolled, an incompatible setter latches HOLD rather than falling back.
func (e *StateMachineEngine) strictModeLocked(ctx context.Context) (bool, error) {
	if e.authorityFault {
		return false, fmt.Errorf("state machine authority requires reconciliation")
	}
	if e.persistence == nil {
		if e.authorityStore != nil {
			return false, fmt.Errorf("strict state machine store missing")
		}
		return false, nil
	}
	strict, err := e.persistence.authorityMode(ctx)
	if err != nil {
		return false, err
	}
	if strict && e.authorityStore == nil {
		if len(e.definitions) != 0 || len(e.instances) != 0 {
			return false, fmt.Errorf("strict authority must be configured before definitions or instances")
		}
		e.authorityStore = e.persistence
		e.authorityGraphs = make(map[string]string)
		e.authorityRevisions = make(map[string]int64)
	}
	if e.authorityStore != nil && (!strict || e.authorityStore != e.persistence) {
		return false, fmt.Errorf("state machine authority identity changed")
	}
	return strict, nil
}
func (e *StateMachineEngine) strictRegisterLocked(ctx context.Context, def *StateMachineDefinition) error {
	copied, digest, err := strictCopyDefinition(def)
	if err != nil {
		return err
	}
	if prior, ok := e.authorityGraphs[def.Name]; ok && prior != digest {
		return fmt.Errorf("strict workflow graph replacement refused")
	}
	if err := e.authorityStore.bindStrictGraph(ctx, def.Name, digest); err != nil {
		return err
	}
	e.definitions[def.Name] = copied
	e.authorityGraphs[def.Name] = digest
	return nil
}
func (e *StateMachineEngine) strictCreateLocked(ctx context.Context, kind, id string, def *StateMachineDefinition, initial map[string]any) (*WorkflowInstance, error) {
	if id == "" || len(id) > 256 || !utf8.ValidString(id) {
		return nil, fmt.Errorf("strict workflow instance identity invalid")
	}
	data, err := strictCloneData(initial)
	if err != nil {
		return nil, err
	}
	if data == nil {
		data = make(map[string]any)
	}
	if _, err := strictDigest(data); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	inst := &WorkflowInstance{ID: id, WorkflowType: kind, CurrentState: def.InitialState, Data: data, StartTime: now, LastUpdated: now}
	if state := def.States[def.InitialState]; state.IsFinal {
		inst.Completed = true
		if state.IsError {
			inst.Error = "Workflow ended in error state"
		}
	}
	latest, err := e.authorityStore.createStrictWorkflow(ctx, inst, e.authorityGraphs[kind])
	if err != nil {
		e.holdUncertainLocked(id)
		return nil, err
	}
	e.instances[id] = latest.instance
	e.instancesByType[kind] = append(e.instancesByType[kind], id)
	e.authorityRevisions[id] = 1
	return strictCopyInstance(latest.instance)
}
func (e *StateMachineEngine) strictLoadLocked(ctx context.Context) error {
	store := e.authorityStore
	store.authorityMu.Lock()
	defer store.authorityMu.Unlock()
	if err := store.requireStrictWorkflowAuthorityLocked(ctx); err != nil {
		return err
	}
	if len(e.transitioning) > 0 {
		return fmt.Errorf("strict workflow load refused during transition")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin strict load: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := store.strictRequireMarker(ctx, tx); err != nil {
		return err
	}
	instances := make(map[string]*WorkflowInstance)
	types := make(map[string][]string)
	revisions := make(map[string]int64)
	var pending []string
	for kind, digest := range e.authorityGraphs {
		if err := strictGraph(ctx, tx, kind, digest); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+strictRowColumns+strictRowJoin+" WHERE i.workflow_type=?", kind)
		if err != nil {
			return fmt.Errorf("query strict workflow rows: %w", err)
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() {
				row, err := store.scanStrictRow(rows)
				if err != nil {
					return err
				}
				inst := row.instance
				if row.graph != digest {
					return fmt.Errorf("strict workflow graph identity changed")
				}
				if _, err := strictCloneData(inst.Data); err != nil {
					return err
				}
				if e.definitions[kind].States[inst.CurrentState] == nil {
					return fmt.Errorf("strict workflow state missing from pinned graph")
				}
				instances[inst.ID] = inst
				types[kind] = append(types[kind], inst.ID)
				revisions[inst.ID] = row.revision
				if row.pending {
					pending = append(pending, inst.ID)
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("read strict workflow rows: %w", err)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("strict workflow readback uncertain: %w", err)
	}
	e.instances = instances
	e.instancesByType = types
	e.authorityRevisions = revisions
	for _, id := range pending {
		e.holdUncertainLocked(id)
	}
	return nil
}
func (e *StateMachineEngine) strictTriggerLocked(ctx context.Context, id, edge string, input map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("strict transition canceled: %w", err)
	}
	if e.stopping.Load() || e.uncertain[id] || e.transitioning[id] {
		return fmt.Errorf("strict transition unavailable")
	}
	local := e.instances[id]
	if local == nil {
		return fmt.Errorf("strict workflow instance not loaded")
	}
	def := e.definitions[local.WorkflowType]
	if def == nil {
		return fmt.Errorf("strict workflow definition not loaded")
	}
	data, err := strictCloneData(input)
	if err != nil {
		return err
	}
	if data == nil {
		data = make(map[string]any)
	}
	if _, err := strictDigest(data); err != nil {
		return err
	}
	store := e.authorityStore
	e.transitioning[id] = true
	defer delete(e.transitioning, id)
	claim, err := store.claimStrictWorkflow(ctx, id, edge, def, e.authorityGraphs[local.WorkflowType], e.authorityRevisions[id], data)
	if err != nil {
		if claim.token != "" {
			e.holdUncertainLocked(id)
		}
		return err
	}
	// A committed pending receipt survives any callback failure, panic or
	// cancellation. Keep the local hold until exact completion is read back.
	e.holdUncertainLocked(id)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("strict claim held before callback: %w", err)
	}
	if err := store.admitStrictCallback(ctx); err != nil {
		return err
	}
	source := claim.source.instance
	now := time.Now().UTC()
	event := TransitionEvent{WorkflowID: id, TransitionID: edge, FromState: claim.from, ToState: claim.to, Timestamp: now, Data: data}
	if handler := e.transitionHandler; handler != nil {
		err := func() error {
			e.mutex.Unlock()
			defer e.mutex.Lock()
			return runStrictHandler(ctx, handler, event, make(map[*CompositeTransitionHandler]bool))
		}()
		if err != nil {
			return fmt.Errorf("strict transition callback outcome requires reconciliation: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("strict transition callback outcome requires reconciliation: %w", err)
	}
	strict, err := e.strictModeLocked(ctx)
	if err != nil {
		return err
	}
	if !strict || e.authorityStore != store || e.definitions[source.WorkflowType] != def || e.instances[id] != local {
		return fmt.Errorf("strict transition authority changed after callback")
	}
	next, err := strictCopyInstance(source)
	if err != nil {
		return err
	}
	edits, err := strictCloneData(event.Data)
	if err != nil {
		return err
	}
	if next.Data == nil {
		next.Data = make(map[string]any)
	}
	maps.Copy(next.Data, edits)
	next.Data, err = strictCloneData(next.Data)
	if err != nil {
		return err
	}
	next.PreviousState = claim.from
	next.CurrentState = claim.to
	next.LastUpdated = now
	if state := def.States[claim.to]; state.IsFinal {
		next.Completed = true
		if state.IsError {
			next.Error = "Workflow ended in error state"
		}
	}
	// Stage detached event edits for each tracker, never the full persisted
	// instance or a map still owned by a callback. Validate before finish.
	updates := e.strictConnectorTargetsLocked()
	for i := range updates {
		updates[i].data, err = strictCloneData(edits)
		if err != nil {
			return err
		}
	}
	latest, err := store.finishStrictWorkflow(ctx, claim, next)
	if err != nil {
		return err
	}
	e.instances[id] = latest.instance
	e.authorityRevisions[id] = latest.revision
	e.clearUncertainLocked(id)
	// SetState stores synchronously and dispatches notifications asynchronously.
	// Keep the writes ordered with the local revision before admitting another edge.
	for _, u := range updates {
		u.tracker.SetState(u.resourceType, id, latest.instance.CurrentState, u.data)
	}
	return nil
}

type strictConnectorUpdate struct {
	tracker      *StateTracker
	resourceType string
	data         map[string]any
}

// Keep the normal callback order, skipping only built-in connectors, including
// those in a composite borrowed from a different (possibly legacy) engine.
func runStrictHandler(ctx context.Context, handler TransitionHandler, event TransitionEvent, active map[*CompositeTransitionHandler]bool) error {
	switch h := handler.(type) {
	case *CompositeTransitionHandler:
		if active[h] {
			return fmt.Errorf("cyclic strict transition handler")
		}
		active[h] = true
		defer delete(active, h)
		for _, child := range h.snapshot() {
			if err := runStrictHandler(ctx, child, event, active); err != nil {
				return err
			}
		}
	case *stateConnectorListener:
		return nil
	default:
		return handler.HandleTransition(ctx, event)
	}
	return nil
}

// A connector may have started or been detached while callbacks ran. Inspect
// only the current concrete chain without invoking user code. A saved handler,
// replayed event or nested transition cannot supply a target for this claim.
func (e *StateMachineEngine) strictConnectorTargetsLocked() []strictConnectorUpdate {
	var updates []strictConnectorUpdate
	seen := make(map[*CompositeTransitionHandler]bool)
	add := func(tracker *StateTracker, resource string) {
		for _, u := range updates {
			if u.tracker == tracker && u.resourceType == resource {
				return
			}
		}
		updates = append(updates, strictConnectorUpdate{tracker: tracker, resourceType: resource})
	}
	var collect func(TransitionHandler)
	collect = func(handler TransitionHandler) {
		switch h := handler.(type) {
		case *CompositeTransitionHandler:
			if !seen[h] {
				seen[h] = true
				for _, child := range h.snapshot() {
					collect(child)
				}
			}
		case *stateConnectorListener:
			if h.engine == e {
				h.targets(add)
			}
		}
	}
	collect(e.transitionHandler)
	return updates
}

func (e *StateMachineEngine) authorityReadCopyLocked(inst *WorkflowInstance) (*WorkflowInstance, error) {
	if e.authorityStore != nil {
		return strictCopyInstance(inst)
	}
	return inst, nil
}
func (e *StateMachineEngine) authoritySnapshotLocked(inst *WorkflowInstance) (*WorkflowInstance, error) {
	if e.authorityStore != nil {
		return strictCopyInstance(inst)
	}
	snapshot := *inst
	snapshot.Data = maps.Clone(inst.Data)
	return &snapshot, nil
}
