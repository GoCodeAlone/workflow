package interfaces_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
)

func guardedFixturePlan(mode interfaces.GuardedMigrationMode) interfaces.GuardedMigrationPlan {
	p := interfaces.GuardedMigrationPlan{
		ContractVersion: interfaces.GuardedMigrationContractV1,
		Mode:            mode, SourceSHA256: strings.Repeat("a", 64),
		PredecessorSHA256: strings.Repeat("b", 64),
		SuccessorSHA256:   strings.Repeat("c", 64),
		TargetSHA256:      strings.Repeat("d", 64),
		ScopeSHA256:       strings.Repeat("e", 64),
	}
	if mode == interfaces.GuardedMigrationVerify {
		p.PredecessorSHA256 = p.SuccessorSHA256
	}
	return p
}

func TestGuardedMigrationPlanValidationAndDigest(t *testing.T) {
	p := guardedFixturePlan(interfaces.GuardedMigrationApply)
	const expected = "511034cdfb237858f31f2f879189f47638305d592a53aef1ad6fa5ea17917278"
	got, err := p.Digest()
	if err != nil || got != expected {
		t.Fatalf("canonical V1 digest mismatch: %v", err)
	}
	// Every bound field changes the digest. Invalid/equal modes fail closed.
	for _, tc := range []struct {
		name string
		edit func(*interfaces.GuardedMigrationPlan)
	}{
		{"source", func(x *interfaces.GuardedMigrationPlan) { x.SourceSHA256 = strings.Repeat("f", 64) }},
		{"predecessor", func(x *interfaces.GuardedMigrationPlan) { x.PredecessorSHA256 = strings.Repeat("f", 64) }},
		{"successor", func(x *interfaces.GuardedMigrationPlan) { x.SuccessorSHA256 = strings.Repeat("f", 64) }},
		{"target", func(x *interfaces.GuardedMigrationPlan) { x.TargetSHA256 = strings.Repeat("f", 64) }},
		{"scope", func(x *interfaces.GuardedMigrationPlan) { x.ScopeSHA256 = strings.Repeat("f", 64) }},
		{"mode", func(x *interfaces.GuardedMigrationPlan) {
			x.Mode = interfaces.GuardedMigrationVerify
			x.PredecessorSHA256 = x.SuccessorSHA256
		}},
	} {
		t.Run("binding_"+tc.name, func(t *testing.T) {
			plan := p
			tc.edit(&plan)
			digest, err := plan.Digest()
			if err != nil || digest == "" || digest == expected {
				t.Fatalf("changed binding did not change digest: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit func(*interfaces.GuardedMigrationPlan)
	}{
		{"wrong_version", func(x *interfaces.GuardedMigrationPlan) { x.ContractVersion = "workflow.guarded-migration.v2" }},
		{"wrong_mode", func(x *interfaces.GuardedMigrationPlan) { x.Mode = "force" }},
		{"same_state_apply", func(x *interfaces.GuardedMigrationPlan) { x.PredecessorSHA256 = x.SuccessorSHA256 }},
		{"different_state_verify", func(x *interfaces.GuardedMigrationPlan) { x.Mode = interfaces.GuardedMigrationVerify }},
		{"missing_source", func(x *interfaces.GuardedMigrationPlan) { x.SourceSHA256 = "" }},
		{"zero_digest", func(x *interfaces.GuardedMigrationPlan) { x.TargetSHA256 = strings.Repeat("0", 64) }},
		{"uppercase_digest", func(x *interfaces.GuardedMigrationPlan) { x.ScopeSHA256 = strings.Repeat("A", 64) }},
		{"not_hex", func(x *interfaces.GuardedMigrationPlan) { x.SuccessorSHA256 = strings.Repeat("g", 64) }},
		{"wrong_length", func(x *interfaces.GuardedMigrationPlan) { x.PredecessorSHA256 = strings.Repeat("b", 63) }},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			plan := p
			tc.edit(&plan)
			digest, err := plan.Digest()
			if !errors.Is(err, interfaces.ErrValidation) || digest != "" {
				t.Fatalf("invalid plan produced digest or wrong error")
			}
		})
	}
}

func TestGuardedMigrationRequestKeepsLocalInputsOffWire(t *testing.T) {
	req := interfaces.GuardedMigrationRequest{
		Migration: interfaces.MigrationRequest{
			DSN:     "postgres://fixture:never-log@localhost/db",
			Source:  interfaces.MigrationSource{Dir: "/private/local/source"},
			Options: interfaces.MigrationOptions{Timeout: time.Second},
		},
		Plan: guardedFixturePlan(interfaces.GuardedMigrationApply),
	}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "never-log") || strings.Contains(string(wire), "private/local") ||
		strings.Contains(string(wire), "postgres://") {
		t.Fatal("protected local migration inputs reached the wire")
	}
	var roundTrip interfaces.GuardedMigrationRequest
	if err := json.Unmarshal(wire, &roundTrip); err != nil || roundTrip.Plan != req.Plan {
		t.Fatal("plan binding did not round trip")
	}
	if roundTrip.Migration.DSN != "" || roundTrip.Migration.Source.Dir != "" {
		t.Fatal("local input reappeared on decode")
	}
	for _, tc := range []struct {
		name string
		edit func(*interfaces.GuardedMigrationRequest)
	}{
		{"missing_dsn", func(x *interfaces.GuardedMigrationRequest) { x.Migration.DSN = "" }},
		{"missing_source", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Source.Dir = "" }},
		{"ambiguous_source", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Source.Files = []string{"another.sql"} }},
		{"negative_timeout", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Options.Timeout = -time.Second }},
		{"ambiguous_steps", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Options.Steps = 1 }},
		{"ambiguous_version", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Options.Version = "other" }},
		{"dry_run_instead_of_verify", func(x *interfaces.GuardedMigrationRequest) { x.Migration.Options.DryRun = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := req
			tc.edit(&refused)
			err := refused.Validate()
			if !errors.Is(err, interfaces.ErrValidation) || strings.Contains(err.Error(), "never-log") {
				t.Fatal("invalid request accepted or unsafe error")
			}
		})
	}
}

func guardedFixtureReceipt(t *testing.T, p interfaces.GuardedMigrationPlan, outcome interfaces.GuardedMigrationOutcome) interfaces.GuardedMigrationReceipt {
	t.Helper()
	digest, err := p.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r := interfaces.GuardedMigrationReceipt{
		ContractVersion: interfaces.GuardedMigrationContractV1, PlanSHA256: digest,
		Outcome: outcome, ObservedSourceSHA256: p.SourceSHA256,
		ObservedTargetSHA256: p.TargetSHA256, ObservedScopeSHA256: p.ScopeSHA256,
		BeforeSHA256: p.PredecessorSHA256, AfterSHA256: p.SuccessorSHA256,
		TransactionVerified: true, ReadbackVerified: true,
		WriteCommitted: outcome == interfaces.GuardedMigrationApplied, NoWrites: outcome != interfaces.GuardedMigrationApplied,
	}
	if outcome == interfaces.GuardedMigrationAlreadyCurrent {
		r.BeforeSHA256 = p.SuccessorSHA256
	}
	return r
}

func TestGuardedMigrationReceiptValidatesExactOutcome(t *testing.T) {
	apply := guardedFixturePlan(interfaces.GuardedMigrationApply)
	verify := guardedFixturePlan(interfaces.GuardedMigrationVerify)
	for _, tc := range []struct {
		name    string
		plan    interfaces.GuardedMigrationPlan
		outcome interfaces.GuardedMigrationOutcome
	}{
		{"verified_read_only", verify, interfaces.GuardedMigrationVerified},
		{"acknowledged_applied", apply, interfaces.GuardedMigrationApplied},
		{"already_current_no_write", apply, interfaces.GuardedMigrationAlreadyCurrent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := guardedFixtureReceipt(t, tc.plan, tc.outcome)
			if err := r.ValidateSuccess(tc.plan); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit func(*interfaces.GuardedMigrationReceipt)
	}{
		{"unknown_even_with_positive_flags", func(r *interfaces.GuardedMigrationReceipt) { r.Outcome = interfaces.GuardedMigrationUnknown }},
		{"refused_even_with_positive_flags", func(r *interfaces.GuardedMigrationReceipt) { r.Outcome = interfaces.GuardedMigrationRefused }},
		{"different_plan", func(r *interfaces.GuardedMigrationReceipt) { r.PlanSHA256 = strings.Repeat("f", 64) }},
		{"wrong_source", func(r *interfaces.GuardedMigrationReceipt) { r.ObservedSourceSHA256 = strings.Repeat("f", 64) }},
		{"wrong_target", func(r *interfaces.GuardedMigrationReceipt) { r.ObservedTargetSHA256 = strings.Repeat("f", 64) }},
		{"wrong_scope", func(r *interfaces.GuardedMigrationReceipt) { r.ObservedScopeSHA256 = strings.Repeat("f", 64) }},
		{"wrong_predecessor", func(r *interfaces.GuardedMigrationReceipt) { r.BeforeSHA256 = strings.Repeat("f", 64) }},
		{"wrong_successor", func(r *interfaces.GuardedMigrationReceipt) { r.AfterSHA256 = strings.Repeat("f", 64) }},
		{"wrong_version", func(r *interfaces.GuardedMigrationReceipt) { r.ContractVersion = "other" }},
		{"missing_transaction", func(r *interfaces.GuardedMigrationReceipt) { r.TransactionVerified = false }},
		{"commit_unacknowledged", func(r *interfaces.GuardedMigrationReceipt) { r.WriteCommitted = false }},
		{"missing_readback", func(r *interfaces.GuardedMigrationReceipt) { r.ReadbackVerified = false }},
		{"contradictory_write", func(r *interfaces.GuardedMigrationReceipt) { r.NoWrites = true }},
		{"verify_not_apply", func(r *interfaces.GuardedMigrationReceipt) { r.Outcome = interfaces.GuardedMigrationVerified }},
		{"replay_claims_new_write", func(r *interfaces.GuardedMigrationReceipt) {
			r.Outcome = interfaces.GuardedMigrationAlreadyCurrent
			r.BeforeSHA256 = apply.SuccessorSHA256
		}},
		{"replay_without_successor_before", func(r *interfaces.GuardedMigrationReceipt) {
			r.Outcome = interfaces.GuardedMigrationAlreadyCurrent
			r.WriteCommitted = false
			r.NoWrites = true
		}},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			r := guardedFixtureReceipt(t, apply, interfaces.GuardedMigrationApplied)
			tc.edit(&r)
			if err := r.ValidateSuccess(apply); !errors.Is(err, interfaces.ErrValidation) {
				t.Fatal("invalid receipt admitted")
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit func(*interfaces.GuardedMigrationReceipt)
	}{
		{"read_only_with_write_commit", func(r *interfaces.GuardedMigrationReceipt) { r.WriteCommitted = true }},
		{"read_only_unproved", func(r *interfaces.GuardedMigrationReceipt) { r.NoWrites = false }},
		{"apply_not_verify", func(r *interfaces.GuardedMigrationReceipt) {
			r.Outcome = interfaces.GuardedMigrationApplied
			r.NoWrites = false
			r.WriteCommitted = true
		}},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			r := guardedFixtureReceipt(t, verify, interfaces.GuardedMigrationVerified)
			tc.edit(&r)
			if err := r.ValidateSuccess(verify); !errors.Is(err, interfaces.ErrValidation) {
				t.Fatal("write or unproved read-only receipt admitted")
			}
		})
	}
}

func TestGuardedMigrationStrictWire(t *testing.T) {
	p := guardedFixturePlan(interfaces.GuardedMigrationApply)
	planWire, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := interfaces.DecodeGuardedMigrationPlan(planWire)
	if err != nil || decoded != p {
		t.Fatal("exact plan wire refused")
	}
	for _, malformed := range []string{
		strings.Replace(string(planWire), "\"mode\":\"apply\"", "\"mode\":\"verify\",\"mode\":\"apply\"", 1),
		strings.Replace(string(planWire), "\"mode\"", "\"Mode\"", 1),
		string(planWire) + "{}",
		strings.Replace(string(planWire), "\"mode\":\"apply\",", "", 1),
		strings.Replace(string(planWire), "\"mode\":\"apply\"", "\"mode\":null", 1),
	} {
		if _, err := interfaces.DecodeGuardedMigrationPlan([]byte(malformed)); !errors.Is(err, interfaces.ErrValidation) {
			t.Fatal("ambiguous plan wire accepted")
		}
	}

	r := guardedFixtureReceipt(t, p, interfaces.GuardedMigrationApplied)
	wire, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := interfaces.DecodeGuardedMigrationSuccess(wire, p)
	if err != nil || accepted != r {
		t.Fatal("exact receipt wire refused")
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"duplicate_boolean", strings.Replace(string(wire), "\"no_writes\":false", "\"no_writes\":true,\"no_writes\":false", 1)},
		{"case_alias", strings.Replace(string(wire), "\"no_writes\"", "\"No_Writes\"", 1)},
		{"missing_false", strings.Replace(string(wire), ",\"no_writes\":false", "", 1)},
		{"null_false", strings.Replace(string(wire), "\"no_writes\":false", "\"no_writes\":null", 1)},
		{"wrong_type", strings.Replace(string(wire), "\"no_writes\":false", "\"no_writes\":\"false\"", 1)},
		{"unknown_field", strings.TrimSuffix(string(wire), "}") + ",\"diagnostic\":\"never-log\"}"},
		{"trailing_object", string(wire) + "{}"},
		{"invalid_utf8", string(wire) + string([]byte{0xff})},
		{"oversize", string(wire) + strings.Repeat(" ", interfaces.MaxGuardedMigrationWireBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := interfaces.DecodeGuardedMigrationSuccess([]byte(tc.raw), p)
			if !errors.Is(err, interfaces.ErrValidation) || got != (interfaces.GuardedMigrationReceipt{}) ||
				strings.Contains(err.Error(), "never-log") {
				t.Fatal("invalid or unsafe receipt wire accepted")
			}
		})
	}
	t.Run("bound_unknown_has_no_success_authority", func(t *testing.T) {
		unknown := r
		unknown.Outcome = interfaces.GuardedMigrationUnknown
		unknown.ReadbackVerified = false
		wire, err := json.Marshal(unknown)
		if err != nil {
			t.Fatal(err)
		}
		got, err := interfaces.DecodeGuardedMigrationSuccess(wire, p)
		if !errors.Is(err, interfaces.ErrValidation) ||
			got != (interfaces.GuardedMigrationReceipt{Outcome: interfaces.GuardedMigrationUnknown}) {
			t.Fatal("unknown response acquired a success receipt")
		}
		unknown.PlanSHA256 = strings.Repeat("f", 64)
		wire, err = json.Marshal(unknown)
		if err != nil {
			t.Fatal(err)
		}
		got, err = interfaces.DecodeGuardedMigrationSuccess(wire, p)
		if !errors.Is(err, interfaces.ErrValidation) || got != (interfaces.GuardedMigrationReceipt{}) {
			t.Fatal("foreign unknown response was attributed to this plan")
		}
	})
}

type legacyMigrationOnlyFixture struct{}

func (legacyMigrationOnlyFixture) Name() string { return "legacy" }
func (legacyMigrationOnlyFixture) Up(context.Context, interfaces.MigrationRequest) (interfaces.MigrationResult, error) {
	return interfaces.MigrationResult{}, nil
}
func (legacyMigrationOnlyFixture) Down(context.Context, interfaces.MigrationRequest) (interfaces.MigrationResult, error) {
	return interfaces.MigrationResult{}, nil
}
func (legacyMigrationOnlyFixture) Goto(context.Context, interfaces.MigrationRequest, string) (interfaces.MigrationResult, error) {
	return interfaces.MigrationResult{}, nil
}
func (legacyMigrationOnlyFixture) Status(context.Context, interfaces.MigrationRequest) (interfaces.MigrationStatus, error) {
	return interfaces.MigrationStatus{}, nil
}

var _ interfaces.MigrationDriver = legacyMigrationOnlyFixture{}

func TestGuardedMigrationLegacyDriverDoesNotImplicitlyQualify(t *testing.T) {
	var legacy interfaces.MigrationDriver = legacyMigrationOnlyFixture{}
	if _, ok := legacy.(interfaces.GuardedMigrationDriver); ok {
		t.Fatal("legacy driver implicitly acquired guarded authority")
	}
}
