package module

import (
	"context"
	"fmt"
	"strings"

	"github.com/GoCodeAlone/modular"
)

// StateMachineStateConnectorName is the standard service name
const StateMachineStateConnectorName = "workflow.connector.statemachine"

// ResourceStateMapping defines how a resource maps to a state machine
type ResourceStateMapping struct {
	ResourceType  string // Type of resource (e.g., "orders", "users")
	StateMachine  string // Name of the state machine
	InstanceIDKey string // Field in resource data that maps to state machine instance ID
}

// Keep the built-in listener in the ordinary handler chain so replacing a
// handler still detaches it. Strict dispatch recognizes this concrete type.
type stateConnectorListener struct {
	engine     *StateMachineEngine
	engineName string
	connector  *StateMachineStateConnector
}

func (l *stateConnectorListener) targets(visit func(*StateTracker, string)) {
	for _, mapping := range l.connector.mappings {
		if mapping.StateMachine == l.engineName || strings.HasSuffix(l.engineName, "."+mapping.StateMachine) {
			visit(l.connector.stateTracker, mapping.ResourceType)
		}
	}
}

func (l *stateConnectorListener) HandleTransition(_ context.Context, event TransitionEvent) error {
	// Even a retained handler invoked directly cannot publish a strict state.
	l.engine.mutex.RLock()
	strict := l.engine.authorityStore != nil || (l.engine.persistence != nil && l.engine.persistence.strictEnabled())
	l.engine.mutex.RUnlock()
	if !strict {
		l.targets(func(tracker *StateTracker, resource string) {
			tracker.SetState(resource, event.InstanceID(), event.ToState, event.Data)
		})
	}
	return nil
}

// StateMachineStateConnector connects state machines to state tracking
type StateMachineStateConnector struct {
	name          string
	mappings      []ResourceStateMapping
	stateTracker  *StateTracker
	stateMachines map[string]*StateMachineEngine // name -> engine
	app           modular.Application
}

// NewStateMachineStateConnector creates a new connector
func NewStateMachineStateConnector(name string) *StateMachineStateConnector {
	if name == "" {
		name = StateMachineStateConnectorName
	}

	return &StateMachineStateConnector{
		name:          name,
		mappings:      make([]ResourceStateMapping, 0),
		stateMachines: make(map[string]*StateMachineEngine),
	}
}

// Name returns the service name
func (c *StateMachineStateConnector) Name() string {
	return c.name
}

// Init initializes the connector
func (c *StateMachineStateConnector) Init(app modular.Application) error {
	c.app = app
	return nil
}

// Configure sets up the connector with resource mappings
func (c *StateMachineStateConnector) Configure(mappings []ResourceStateMapping) error {
	c.mappings = mappings
	return nil
}

// RegisterMapping adds a resource mapping
func (c *StateMachineStateConnector) RegisterMapping(resourceType, stateMachine, instanceIDKey string) {
	c.mappings = append(c.mappings, ResourceStateMapping{
		ResourceType:  resourceType,
		StateMachine:  stateMachine,
		InstanceIDKey: instanceIDKey,
	})
}

// Start connects to state machines and sets up listeners
func (c *StateMachineStateConnector) Start(ctx context.Context) error {
	// Find all state machine engines
	for name, svc := range c.app.SvcRegistry() {
		if engine, ok := svc.(*StateMachineEngine); ok {
			c.stateMachines[name] = engine
		}
	}

	// Find the state tracker service
	var stateTrackerSvc any
	err := c.app.GetService(StateTrackerName, &stateTrackerSvc)
	if err != nil || stateTrackerSvc == nil {
		// Try to find by scanning all services
		for _, svc := range c.app.SvcRegistry() {
			if tracker, ok := svc.(*StateTracker); ok {
				stateTrackerSvc = tracker
				break
			}
		}
	}

	if stateTrackerSvc == nil {
		return fmt.Errorf("state tracker service not found")
	}

	var ok bool
	c.stateTracker, ok = stateTrackerSvc.(*StateTracker)
	if !ok {
		return fmt.Errorf("invalid state tracker service type")
	}

	// Set up transition listeners for each state machine
	for engineName, engine := range c.stateMachines {
		engine.addTransitionListener(&stateConnectorListener{engine: engine, engineName: engineName, connector: c})
	}

	// Set up initial state for all existing instances
	for _, mapping := range c.mappings {
		if engine, ok := c.findStateMachineByName(mapping.StateMachine); ok {
			c.seedTracker(engine, mapping.ResourceType)
		}
	}

	return nil
}

// Serialize snapshot and publication with strict completion. Otherwise an
// older startup or refresh snapshot could overwrite a newer tracker entry.
func (c *StateMachineStateConnector) seedTracker(engine *StateMachineEngine, resourceType string) {
	engine.mutex.RLock()
	defer engine.mutex.RUnlock()
	instances, err := engine.allInstancesSnapshotLocked()
	if err == nil {
		for _, instance := range instances {
			c.stateTracker.SetState(resourceType, instance.ID, instance.CurrentState, instance.Data)
		}
	}
}

// findStateMachineByName finds a state machine engine by name or suffix
func (c *StateMachineStateConnector) findStateMachineByName(name string) (*StateMachineEngine, bool) {
	// Try exact match first
	if engine, ok := c.stateMachines[name]; ok {
		return engine, true
	}

	// Try suffix match
	for engineName, engine := range c.stateMachines {
		if strings.HasSuffix(engineName, "."+name) {
			return engine, true
		}
	}

	return nil, false
}

// Stop stops the connector
func (c *StateMachineStateConnector) Stop(ctx context.Context) error {
	return nil // Nothing to stop
}

// UpdateResourceState gets the current state from the state machine and updates the tracker
func (c *StateMachineStateConnector) UpdateResourceState(resourceType, resourceID string) error {
	// Find mapping for this resource type
	var mapping *ResourceStateMapping
	for i, m := range c.mappings {
		if m.ResourceType == resourceType {
			mapping = &c.mappings[i]
			break
		}
	}

	if mapping == nil {
		return fmt.Errorf("no mapping found for resource type: %s", resourceType)
	}

	// Find the state machine
	engine, ok := c.findStateMachineByName(mapping.StateMachine)
	if !ok {
		return fmt.Errorf("state machine not found: %s", mapping.StateMachine)
	}

	engine.mutex.RLock()
	defer engine.mutex.RUnlock()
	instance, err := engine.instanceSnapshotLocked(resourceID)
	if err != nil {
		return fmt.Errorf("failed to get state machine instance: %w", err)
	}

	// Update the state tracker
	c.stateTracker.SetState(
		resourceType,
		resourceID,
		instance.CurrentState,
		instance.Data,
	)

	return nil
}

// GetResourceState gets the current state for a resource
func (c *StateMachineStateConnector) GetResourceState(resourceType, resourceID string) (string, map[string]any, error) {
	// Check if we have state info in the tracker
	stateInfo, exists := c.stateTracker.GetState(resourceType, resourceID)
	if exists {
		return stateInfo.CurrentState, stateInfo.Data, nil
	}

	// If not in tracker, try to fetch from state machine
	err := c.UpdateResourceState(resourceType, resourceID)
	if err != nil {
		return "", nil, err
	}

	// Now it should be in the tracker
	stateInfo, exists = c.stateTracker.GetState(resourceType, resourceID)
	if exists {
		return stateInfo.CurrentState, stateInfo.Data, nil
	}

	return "", nil, fmt.Errorf("resource state not found")
}

// GetEngineForResourceType finds the state machine engine for a resource type
func (c *StateMachineStateConnector) GetEngineForResourceType(resourceType string) (string, bool) {
	// Find mapping for this resource type
	for _, mapping := range c.mappings {
		if mapping.ResourceType == resourceType {
			return mapping.StateMachine, true
		}
	}
	return "", false
}

// ProvidesServices returns the services provided by this module
func (c *StateMachineStateConnector) ProvidesServices() []modular.ServiceProvider {
	return []modular.ServiceProvider{
		{
			Name:        c.name,
			Description: "Connector between state machines and state tracking",
			Instance:    c,
		},
	}
}

// RequiresServices returns the services required by this module
func (c *StateMachineStateConnector) RequiresServices() []modular.ServiceDependency {
	return []modular.ServiceDependency{
		{
			Name:     StateTrackerName,
			Required: true,
		},
	}
}
