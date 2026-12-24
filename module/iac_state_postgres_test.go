package module_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/module"
)

// mockPGConn implements module.PostgresConn for testing without a real database.
type mockPGConn struct {
	rows  map[string]*module.IaCState // resource_id -> state
	locks map[string]bool
}

type blockingAcquirePGConn struct {
	*mockPGConn
	entered chan struct{}
	release chan struct{}
}

type scanErrRows struct {
	scanned bool
}

type scanSuccessRows struct {
	scanned bool
}

type scanBadJSONRows struct {
	scanned bool
	cfgJSON string
	outJSON string
}

func (r *scanErrRows) Next() bool {
	if r.scanned {
		return false
	}
	r.scanned = true
	return true
}

func (r *scanErrRows) Scan(_ ...any) error {
	return fmt.Errorf("bad row")
}

func (r *scanErrRows) Err() error { return nil }

func (r *scanSuccessRows) Next() bool {
	if r.scanned {
		return false
	}
	r.scanned = true
	return true
}

func (r *scanSuccessRows) Scan(dest ...any) error {
	if len(dest) != 11 {
		return fmt.Errorf("dest len = %d, want 11", len(dest))
	}
	*(dest[0].(*string)) = "site-dns"
	*(dest[1].(*string)) = "infra.dns"
	*(dest[2].(*string)) = "digitalocean"
	*(dest[3].(*string)) = "do-prod"
	*(dest[4].(*string)) = "example.com"
	*(dest[5].(*string)) = "hash-123"
	*(dest[6].(*string)) = "active"
	*(dest[7].(*string)) = `{"domain":"example.com"}`
	*(dest[8].(*string)) = `{"records":[]}`
	*(dest[9].(*[]string)) = []string{"network"}
	*(dest[10].(*string)) = "null"
	return nil
}

func (r *scanSuccessRows) Err() error { return nil }

func (r *scanBadJSONRows) Next() bool {
	if r.scanned {
		return false
	}
	r.scanned = true
	return true
}

func (r *scanBadJSONRows) Scan(dest ...any) error {
	if len(dest) != 11 {
		return fmt.Errorf("dest len = %d, want 11", len(dest))
	}
	*(dest[0].(*string)) = "site-dns"
	*(dest[1].(*string)) = "infra.dns"
	*(dest[2].(*string)) = "digitalocean"
	*(dest[3].(*string)) = "do-prod"
	*(dest[4].(*string)) = "example.com"
	*(dest[5].(*string)) = "hash-123"
	*(dest[6].(*string)) = "active"
	*(dest[7].(*string)) = r.cfgJSON
	*(dest[8].(*string)) = r.outJSON
	*(dest[9].(*[]string)) = []string{"network"}
	*(dest[10].(*string)) = "null"
	return nil
}

func (r *scanBadJSONRows) Err() error { return nil }

func newMockPGConn() *mockPGConn {
	return &mockPGConn{
		rows:  make(map[string]*module.IaCState),
		locks: make(map[string]bool),
	}
}

func newBlockingAcquirePGConn() *blockingAcquirePGConn {
	return &blockingAcquirePGConn{
		mockPGConn: newMockPGConn(),
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (m *mockPGConn) UpsertState(_ context.Context, st *module.IaCState) error {
	if st == nil {
		return fmt.Errorf("state is nil")
	}
	if st.ResourceID == "" {
		return fmt.Errorf("resource_id is empty")
	}
	cp := *st
	m.rows[st.ResourceID] = &cp
	return nil
}

func (m *mockPGConn) GetState(_ context.Context, name string) (*module.IaCState, error) {
	st, ok := m.rows[name]
	if !ok {
		return nil, nil
	}
	cp := *st
	return &cp, nil
}

func (m *mockPGConn) ListRows(_ context.Context) ([]*module.IaCState, error) {
	var results []*module.IaCState
	for _, st := range m.rows {
		cp := *st
		results = append(results, &cp)
	}
	return results, nil
}

func (m *mockPGConn) DeleteRow(_ context.Context, name string) (bool, error) {
	if _, ok := m.rows[name]; !ok {
		return false, nil
	}
	delete(m.rows, name)
	return true, nil
}

func (m *mockPGConn) AcquireAdvisoryLock(_ context.Context, key int64) error {
	k := fmt.Sprint(key)
	if m.locks[k] {
		return fmt.Errorf("already locked: %d", key)
	}
	m.locks[k] = true
	return nil
}

func (m *blockingAcquirePGConn) AcquireAdvisoryLock(ctx context.Context, key int64) error {
	select {
	case <-m.entered:
	default:
		close(m.entered)
		<-m.release
	}
	return m.mockPGConn.AcquireAdvisoryLock(ctx, key)
}

func (m *mockPGConn) ReleaseAdvisoryLock(_ context.Context, key int64) (bool, error) {
	k := fmt.Sprint(key)
	if !m.locks[k] {
		return false, nil
	}
	delete(m.locks, k)
	return true, nil
}

func (m *mockPGConn) Close() {}

func newTestPostgresStore(conn module.PostgresConn) *module.PostgresIaCStateStore {
	return module.NewPostgresIaCStateStoreWithConn(conn)
}

func TestPostgresIaCStateStore_GetState_NotFound(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())
	st, err := store.GetState(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st != nil {
		t.Fatalf("expected nil, got %+v", st)
	}
}

func TestPostgresIaCStateStore_SaveAndGetState(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())

	state := &module.IaCState{
		ResourceID:   "pg-cluster",
		ResourceType: "kubernetes",
		Provider:     "aws",
		ProviderRef:  "aws-provider",
		ProviderID:   "provider-cluster-123",
		ConfigHash:   "config-hash-123",
		Status:       "active",
		Config:       map[string]any{"region": "us-east-1"},
		Outputs:      map[string]any{"endpoint": "https://k8s.example.com"},
		Dependencies: []string{"network"},
	}
	if err := store.SaveState(context.Background(), state); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	got, err := store.GetState(context.Background(), "pg-cluster")
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if got == nil {
		t.Fatal("expected state, got nil")
	}
	if got.Provider != "aws" {
		t.Errorf("Provider = %q, want %q", got.Provider, "aws")
	}
	if got.ProviderRef != "aws-provider" {
		t.Errorf("ProviderRef = %q, want %q", got.ProviderRef, "aws-provider")
	}
	if got.ProviderID != "provider-cluster-123" {
		t.Errorf("ProviderID = %q, want %q", got.ProviderID, "provider-cluster-123")
	}
	if got.ConfigHash != "config-hash-123" {
		t.Errorf("ConfigHash = %q, want %q", got.ConfigHash, "config-hash-123")
	}
	if got.Status != "active" {
		t.Errorf("Status = %q, want %q", got.Status, "active")
	}
	if strings.Join(got.Dependencies, ",") != "network" {
		t.Errorf("Dependencies = %#v, want network", got.Dependencies)
	}
}

func TestPostgresIaCStateStore_SaveState_Nil(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())
	if err := store.SaveState(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil state")
	}
}

func TestPostgresIaCStateStore_SaveState_EmptyID(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())
	if err := store.SaveState(context.Background(), &module.IaCState{}); err == nil {
		t.Fatal("expected error for empty resource_id")
	}
}

func TestPostgresIaCStateStore_ListStates(t *testing.T) {
	conn := newMockPGConn()
	store := newTestPostgresStore(conn)

	states := []*module.IaCState{
		{ResourceID: "r1", ResourceType: "k8s", Provider: "aws", ProviderRef: "aws-east", Status: "active"},
		{ResourceID: "r2", ResourceType: "db", Provider: "gcp", ProviderRef: "gcp-main", Status: "active"},
		{ResourceID: "r3", ResourceType: "k8s", Provider: "aws", ProviderRef: "aws-west", Status: "destroyed"},
	}
	for _, st := range states {
		if err := store.SaveState(context.Background(), st); err != nil {
			t.Fatalf("SaveState %q: %v", st.ResourceID, err)
		}
	}

	all, err := store.ListStates(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListStates(nil): %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ListStates = %d, want 3", len(all))
	}

	filtered, err := store.ListStates(context.Background(), map[string]string{"provider": "aws"})
	if err != nil {
		t.Fatalf("ListStates(provider=aws): %v", err)
	}
	if len(filtered) != 2 {
		t.Errorf("ListStates(provider=aws) = %d, want 2", len(filtered))
	}
	providerRefs := map[string]bool{}
	for _, st := range filtered {
		providerRefs[st.ProviderRef] = true
	}
	for _, want := range []string{"aws-east", "aws-west"} {
		if !providerRefs[want] {
			t.Errorf("filtered ProviderRefs = %#v, want %q", providerRefs, want)
		}
	}
}

func TestScanIaCStateRows_ReturnsScanError(t *testing.T) {
	_, err := module.ScanIaCStateRowsForTest(&scanErrRows{})
	if err == nil {
		t.Fatal("expected scan error, got nil")
	}
	if !strings.Contains(err.Error(), "scan iac_resources row") {
		t.Fatalf("error = %q, want scan iac_resources row", err)
	}
}

func TestScanIaCStateRows_PopulatesProviderRef(t *testing.T) {
	states, err := module.ScanIaCStateRowsForTest(&scanSuccessRows{})
	if err != nil {
		t.Fatalf("ScanIaCStateRowsForTest: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("states = %d, want 1", len(states))
	}
	got := states[0]
	if got.ResourceID != "site-dns" || got.Provider != "digitalocean" || got.ProviderRef != "do-prod" || got.ProviderID != "example.com" {
		t.Fatalf("state = %#v, want provider_ref and provider_id populated", got)
	}
	if got.Config["domain"] != "example.com" {
		t.Fatalf("Config = %#v, want domain", got.Config)
	}
	if strings.Join(got.Dependencies, ",") != "network" {
		t.Fatalf("Dependencies = %#v, want network", got.Dependencies)
	}
}

func TestScanIaCStateRows_ReturnsAppliedConfigDecodeError(t *testing.T) {
	_, err := module.ScanIaCStateRowsForTest(&scanBadJSONRows{cfgJSON: `{`, outJSON: `{}`})
	if err == nil {
		t.Fatal("expected applied_config decode error, got nil")
	}
	if !strings.Contains(err.Error(), "applied_config") {
		t.Fatalf("error = %q, want applied_config context", err)
	}
}

func TestScanIaCStateRows_ReturnsOutputsDecodeError(t *testing.T) {
	_, err := module.ScanIaCStateRowsForTest(&scanBadJSONRows{cfgJSON: `{}`, outJSON: `{`})
	if err == nil {
		t.Fatal("expected outputs decode error, got nil")
	}
	if !strings.Contains(err.Error(), "outputs") {
		t.Fatalf("error = %q, want outputs context", err)
	}
}

func TestPostgresIaCStateStore_DeleteState(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())

	if err := store.SaveState(context.Background(), &module.IaCState{ResourceID: "del-me", Status: "active"}); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	if err := store.DeleteState(context.Background(), "del-me"); err != nil {
		t.Fatalf("DeleteState: %v", err)
	}
	st, err := store.GetState(context.Background(), "del-me")
	if err != nil {
		t.Fatalf("GetState after delete: %v", err)
	}
	if st != nil {
		t.Fatal("expected nil after delete")
	}
}

func TestPostgresIaCStateStore_DeleteState_NotFound(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())
	if err := store.DeleteState(context.Background(), "nonexistent"); err == nil {
		t.Fatal("expected error deleting nonexistent state")
	}
}

func TestPostgresIaCStateStore_LockUnlock(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())

	if err := store.Lock(context.Background(), "res-1"); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if err := store.Lock(context.Background(), "res-1"); err == nil {
		t.Fatal("expected error on double lock")
	}
	if err := store.Unlock(context.Background(), "res-1"); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := store.Lock(context.Background(), "res-1"); err != nil {
		t.Fatalf("Lock after unlock: %v", err)
	}
}

func TestPostgresIaCStateStore_LockDoesNotBlockDifferentResource(t *testing.T) {
	conn := newBlockingAcquirePGConn()
	store := newTestPostgresStore(conn)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- store.Lock(context.Background(), "res-1")
	}()

	select {
	case <-conn.entered:
	case <-time.After(time.Second):
		close(conn.release)
		t.Fatal("first Lock did not reach advisory lock acquisition")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- store.Lock(context.Background(), "res-2")
	}()

	select {
	case err := <-secondDone:
		if err != nil {
			close(conn.release)
			t.Fatalf("second Lock: %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		close(conn.release)
		t.Fatal("different resource Lock blocked behind advisory lock acquisition")
	}

	close(conn.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Lock: %v", err)
	}
}

func TestPostgresIaCStateStore_Unlock_NotLocked(t *testing.T) {
	store := newTestPostgresStore(newMockPGConn())
	if err := store.Unlock(context.Background(), "not-locked"); err == nil {
		t.Fatal("expected error unlocking non-locked resource")
	}
}

func TestPostgresIaCStateStore_Schema_HasProviderID(t *testing.T) {
	if !strings.Contains(module.CreateTableSQL, "provider_ref") {
		t.Error("createTableSQL is missing provider_ref column (required by provider instance scoping)")
	}
	if !strings.Contains(module.CreateTableSQL, "provider_id") {
		t.Error("createTableSQL is missing provider_id column (required by spec)")
	}
	if !strings.Contains(module.CreateTableSQL, "config_hash") {
		t.Error("createTableSQL is missing config_hash column (required by spec)")
	}
}

func TestPostgresIaCStateStore_Migration_AddsColumnsForExistingPreChangeSchema(t *testing.T) {
	legacySchemaColumns := map[string]bool{
		"name":           true,
		"type":           true,
		"status":         true,
		"applied_config": true,
		"outputs":        true,
		"created_at":     true,
		"updated_at":     true,
	}
	newColumns := []string{"provider", "provider_ref", "provider_id", "config_hash", "dependencies", "lifecycle"}

	for _, col := range newColumns {
		if legacySchemaColumns[col] {
			t.Fatalf("test setup invalid: %s already exists in legacy schema", col)
		}
		found := false
		for _, stmt := range module.MigrateTableSQL {
			fields := strings.Fields(stmt)
			if len(fields) >= 9 &&
				strings.EqualFold(fields[0], "ALTER") &&
				strings.EqualFold(fields[1], "TABLE") &&
				fields[2] == "iac_resources" &&
				strings.EqualFold(fields[3], "ADD") &&
				strings.EqualFold(fields[4], "COLUMN") &&
				strings.EqualFold(fields[5], "IF") &&
				strings.EqualFold(fields[6], "NOT") &&
				strings.EqualFold(fields[7], "EXISTS") &&
				fields[8] == col {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("MigrateTableSQL missing additive migration for %q", col)
		}
	}
}

func TestPostgresIaCStateStore_Migration_SkipsAlterForExistingColumns(t *testing.T) {
	columns := []string{
		"name",
		"type",
		"provider",
		"provider_ref",
		"provider_id",
		"status",
		"config_hash",
		"applied_config",
		"outputs",
		"dependencies",
		"lifecycle",
		"created_at",
		"updated_at",
	}
	statements := module.MigrateStatementsForExistingColumnsForTest(columns)
	if len(statements) != 0 {
		t.Fatalf("migration statements = %#v, want none for up-to-date schema", statements)
	}
}

func TestPostgresIaCStateStore_Migration_AltersOnlyMissingColumns(t *testing.T) {
	columns := []string{
		"name",
		"type",
		"provider",
		"provider_id",
		"status",
		"config_hash",
		"applied_config",
		"outputs",
		"lifecycle",
		"created_at",
		"updated_at",
	}
	statements := module.MigrateStatementsForExistingColumnsForTest(columns)
	if len(statements) != 2 {
		t.Fatalf("migration statements = %#v, want provider_ref and dependencies only", statements)
	}
	if !strings.Contains(statements[0], "provider_ref") {
		t.Fatalf("first migration statement = %q, want provider_ref", statements[0])
	}
	if !strings.Contains(statements[1], "dependencies") {
		t.Fatalf("second migration statement = %q, want dependencies", statements[1])
	}
}

type releasingPGConn struct {
	*mockPGConn
	entered      chan struct{}
	proceed      chan bool
	acquireCalls atomic.Int32
	releaseCalls atomic.Int32
	releasing    atomic.Bool
}

func (m *releasingPGConn) AcquireAdvisoryLock(ctx context.Context, key int64) error {
	m.acquireCalls.Add(1)
	return m.mockPGConn.AcquireAdvisoryLock(ctx, key)
}
func (m *releasingPGConn) ReleaseAdvisoryLock(ctx context.Context, key int64) (bool, error) {
	m.releaseCalls.Add(1)
	if m.releasing.Swap(true) {
		return false, fmt.Errorf("unexpected concurrent adapter release")
	}
	defer m.releasing.Store(false)
	m.entered <- struct{}{}
	if !<-m.proceed {
		return false, nil
	}
	return m.mockPGConn.ReleaseAdvisoryLock(ctx, key)
}
func TestPostgresIaCStateStore_UnlockKeepsAcquisitionUntilConfirmed(t *testing.T) {
	conn := &releasingPGConn{mockPGConn: newMockPGConn(), entered: make(chan struct{}), proceed: make(chan bool)}
	store := newTestPostgresStore(conn)
	ctx := t.Context()
	if err := store.Lock(ctx, "resource"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- store.Unlock(ctx, "resource") }()
	select {
	case <-conn.entered:
	case <-time.After(time.Second):
		t.Fatal("unlock did not reach adapter")
	}
	if err := store.Lock(ctx, "resource"); err == nil {
		t.Error("successor admitted before previous release")
	}
	if err := store.Unlock(ctx, "resource"); err == nil {
		t.Error("concurrent duplicate unlock accepted")
	}
	if conn.acquireCalls.Load() != 1 || conn.releaseCalls.Load() != 1 {
		t.Error("duplicate acquire or release reached adapter")
	}
	conn.proceed <- false
	if err := <-done; err == nil {
		t.Error("false database release reported success")
	}
	if err := store.Lock(ctx, "resource"); err == nil {
		t.Error("successor admitted after unconfirmed release")
	}
	go func() { done <- store.Unlock(ctx, "resource") }()
	<-conn.entered
	conn.proceed <- true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := store.Lock(ctx, "resource"); err != nil {
		t.Fatal("successor lock:", err)
	}
}

func TestPostgresIaCStateStore_RejectsImpossiblePoolBeforeIO(t *testing.T) {
	store, err := module.NewPostgresIaCStateStore(t.Context(), "postgres://fixture:fixture@127.0.0.1:1/fixture?sslmode=disable&pool_max_conns=1")
	if store != nil || err == nil || !strings.Contains(err.Error(), "pool_max_conns must be at least 2") {
		t.Fatalf("expected explicit capacity error: store=%v err=%v", store != nil, err)
	}
}
