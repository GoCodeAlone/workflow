package interfaces

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// GuardedMigrationContractV1 identifies the optional, backward-compatible
// migration contract. Ordinary MigrationDriver callers are unchanged.
const GuardedMigrationContractV1 = "workflow.guarded-migration.v1"

// MaxGuardedMigrationWireBytes bounds one nonsecret plan or receipt object.
const MaxGuardedMigrationWireBytes = 4096

type GuardedMigrationMode string

const (
	// Verify is strictly read-only, including migration metadata. It observes
	// one expected state; predecessor and successor must be identical.
	GuardedMigrationVerify GuardedMigrationMode = "verify"
	// Apply authorizes only the exact predecessor-to-successor transition.
	GuardedMigrationApply GuardedMigrationMode = "apply"
)

// GuardedMigrationPlan binds the immutable migration source, canonical
// before/after state, verified database identity and owner-authorized scope.
// All digests are lowercase, nonzero SHA-256 hex, never credentials or raw
// application data. The owner defines and verifies the exact canonical
// projections; the generic contract does not prescribe application schemas.
type GuardedMigrationPlan struct {
	ContractVersion   string               `json:"contract_version"`
	Mode              GuardedMigrationMode `json:"mode"`
	SourceSHA256      string               `json:"source_sha256"`
	PredecessorSHA256 string               `json:"predecessor_sha256"`
	SuccessorSHA256   string               `json:"successor_sha256"`
	TargetSHA256      string               `json:"target_sha256"`
	ScopeSHA256       string               `json:"scope_sha256"`
}

func (p GuardedMigrationPlan) Validate() error {
	if p.ContractVersion != GuardedMigrationContractV1 {
		return guardedMigrationInvalid("unsupported contract version")
	}
	switch p.Mode {
	case GuardedMigrationVerify:
		if p.PredecessorSHA256 != p.SuccessorSHA256 {
			return guardedMigrationInvalid("verify requires one expected state")
		}
	case GuardedMigrationApply:
		if p.PredecessorSHA256 == p.SuccessorSHA256 {
			return guardedMigrationInvalid("apply requires distinct predecessor and successor")
		}
	default:
		return guardedMigrationInvalid("unsupported operation mode")
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"source", p.SourceSHA256},
		{"predecessor", p.PredecessorSHA256},
		{"successor", p.SuccessorSHA256},
		{"target", p.TargetSHA256},
		{"scope", p.ScopeSHA256},
	} {
		if !validGuardedMigrationDigest(field.value) {
			return guardedMigrationInvalid("invalid " + field.name + " digest")
		}
	}
	return nil
}

// Digest is the operation binding. V1 hashes the literal contract version,
// mode, source, predecessor, successor, target and scope, in that order,
// separated by LF and ending in LF. Fixed ASCII fields avoid ambiguous
// concatenation or dependence on a language's JSON encoder.
func (p GuardedMigrationPlan) Digest() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	preimage := strings.Join([]string{
		p.ContractVersion, string(p.Mode), p.SourceSHA256, p.PredecessorSHA256,
		p.SuccessorSHA256, p.TargetSHA256, p.ScopeSHA256, "",
	}, "\n")
	sum := sha256.Sum256([]byte(preimage))
	return hex.EncodeToString(sum[:]), nil
}

// GuardedMigrationRequest contains protected, local migration inputs plus
// the nonsecret plan binding. The local DSN, source path and options are not
// JSON transport fields and must not be logged. The owning installed plugin
// resolves them through its existing migration configuration/credential path.
type GuardedMigrationRequest struct {
	Migration MigrationRequest     `json:"-"`
	Plan      GuardedMigrationPlan `json:"plan"`
}

func (r GuardedMigrationRequest) Validate() error {
	if err := r.Plan.Validate(); err != nil {
		return err
	}
	if err := r.Migration.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.Migration.DSN) == "" ||
		(r.Migration.Source.Dir != "" && strings.TrimSpace(r.Migration.Source.Dir) == "") {
		return guardedMigrationInvalid("local migration inputs are invalid")
	}
	for _, file := range r.Migration.Source.Files {
		if strings.TrimSpace(file) == "" {
			return guardedMigrationInvalid("local migration source is invalid")
		}
	}
	if r.Migration.Source.Dir != "" && len(r.Migration.Source.Files) != 0 {
		return guardedMigrationInvalid("migration source is ambiguous")
	}
	// These ordinary migration options would introduce a second operation
	// selection. Verify is the explicit read-only mode; apply has one target.
	opts := r.Migration.Options
	if opts.Steps != 0 || opts.DryRun || opts.Version != "" || opts.Timeout < 0 {
		return guardedMigrationInvalid("unsupported guarded migration options")
	}
	return nil
}

type GuardedMigrationOutcome string

const (
	GuardedMigrationVerified       GuardedMigrationOutcome = "verified"
	GuardedMigrationApplied        GuardedMigrationOutcome = "applied"
	GuardedMigrationAlreadyCurrent GuardedMigrationOutcome = "already-current"
	GuardedMigrationRefused        GuardedMigrationOutcome = "refused"
	GuardedMigrationUnknown        GuardedMigrationOutcome = "unknown"
)

// GuardedMigrationReceipt is a bounded, nonsecret attestation from the
// registered owner. Digest equality is a structural check, not proof the
// driver actually performed its transaction/custody obligations. A driver
// must qualify those obligations at its real persistence boundary.
type GuardedMigrationReceipt struct {
	ContractVersion      string                  `json:"contract_version"`
	PlanSHA256           string                  `json:"plan_sha256"`
	Outcome              GuardedMigrationOutcome `json:"outcome"`
	ObservedSourceSHA256 string                  `json:"observed_source_sha256"`
	ObservedTargetSHA256 string                  `json:"observed_target_sha256"`
	ObservedScopeSHA256  string                  `json:"observed_scope_sha256"`
	BeforeSHA256         string                  `json:"before_sha256"`
	AfterSHA256          string                  `json:"after_sha256"`
	TransactionVerified  bool                    `json:"transaction_verified"`
	// WriteCommitted attests acknowledged completion of an exact mutation,
	// never a speculative result. NoWrites includes migration metadata.
	WriteCommitted   bool `json:"write_committed"`
	NoWrites         bool `json:"no_writes"`
	ReadbackVerified bool `json:"readback_verified"`
}

// ValidateSuccess admits only a complete exact success receipt for this
// plan. Unknown/refused is never success, even if a faulty plugin returns
// nil error or fills positive flags. Callers must also require no driver
// error and verify the installed driver/authority.
func (r GuardedMigrationReceipt) ValidateSuccess(p GuardedMigrationPlan) error {
	digest, err := p.Digest()
	if err != nil {
		return err
	}
	if r.ContractVersion != GuardedMigrationContractV1 || r.PlanSHA256 != digest ||
		r.ObservedSourceSHA256 != p.SourceSHA256 || r.ObservedTargetSHA256 != p.TargetSHA256 ||
		r.ObservedScopeSHA256 != p.ScopeSHA256 {
		return guardedMigrationInvalid("receipt binding mismatch")
	}
	if !r.TransactionVerified || !r.ReadbackVerified {
		return guardedMigrationInvalid("transaction or readback unverified")
	}
	switch r.Outcome {
	case GuardedMigrationVerified:
		if p.Mode != GuardedMigrationVerify || r.WriteCommitted || !r.NoWrites ||
			r.BeforeSHA256 != p.PredecessorSHA256 || r.AfterSHA256 != p.SuccessorSHA256 {
			return guardedMigrationInvalid("read-only verification mismatch")
		}
	case GuardedMigrationApplied:
		if p.Mode != GuardedMigrationApply || !r.WriteCommitted || r.NoWrites ||
			r.BeforeSHA256 != p.PredecessorSHA256 || r.AfterSHA256 != p.SuccessorSHA256 {
			return guardedMigrationInvalid("applied transition mismatch")
		}
	case GuardedMigrationAlreadyCurrent:
		if p.Mode != GuardedMigrationApply || r.WriteCommitted || !r.NoWrites ||
			r.BeforeSHA256 != p.SuccessorSHA256 || r.AfterSHA256 != p.SuccessorSHA256 {
			return guardedMigrationInvalid("already-current observation mismatch")
		}
	default:
		return guardedMigrationInvalid("guarded migration outcome is not successful")
	}
	return nil
}

// GuardedMigrationDriver is an optional capability of a registered migration
// driver, not a replacement for ordinary Up/Down/Status/Goto. A guarded
// caller MUST fail closed if the installed owner lacks this capability.
//
// Apply must check exact target, scope, source and predecessor in the same
// owned transaction as its DDL, verify the successor before commit, require
// acknowledged commit and independently verify the committed successor in
// readback on the pinned session. The owner must preserve its applicable
// fencing, cancellation, cleanup and retention predicates. Verify must be
// read-only, even for migration metadata. Already-current means an actual
// exact successor observation under the same scope with no new writes; it
// does not attribute that state to a previous execution.
//
// Refused/unknown must return a non-nil error, without a success receipt or
// unbounded/raw diagnostics. An uncertain effect or missing readback is not
// authority to retry a mutation; reconcile exact state through the owning
// contract first.
type GuardedMigrationDriver interface {
	MigrationDriver
	Guarded(ctx context.Context, req GuardedMigrationRequest) (GuardedMigrationReceipt, error)
}

// DecodeGuardedMigrationPlan accepts exactly one bounded V1 plan object.
// The caller supplies the separately resolved protected local inputs.
func DecodeGuardedMigrationPlan(raw []byte) (GuardedMigrationPlan, error) {
	var p GuardedMigrationPlan
	if err := decodeGuardedMigrationObject(raw, &p, []string{
		"contract_version", "mode", "source_sha256", "predecessor_sha256",
		"successor_sha256", "target_sha256", "scope_sha256",
	}); err != nil {
		return GuardedMigrationPlan{}, err
	}
	if err := p.Validate(); err != nil {
		return GuardedMigrationPlan{}, err
	}
	return p, nil
}

// DecodeGuardedMigrationSuccess is the receipt acceptance boundary for a
// serialized plugin result. A syntactically valid refused/unknown receipt
// can be inspected as an outcome, but is always returned with a non-nil
// error. The caller must never log untrusted response bodies.
func DecodeGuardedMigrationSuccess(raw []byte, p GuardedMigrationPlan) (GuardedMigrationReceipt, error) {
	var r GuardedMigrationReceipt
	if err := decodeGuardedMigrationObject(raw, &r, []string{
		"contract_version", "plan_sha256", "outcome", "observed_source_sha256",
		"observed_target_sha256", "observed_scope_sha256", "before_sha256",
		"after_sha256", "transaction_verified", "write_committed", "no_writes",
		"readback_verified",
	}); err != nil {
		return GuardedMigrationReceipt{}, err
	}
	if err := r.ValidateSuccess(p); err != nil {
		// A failed structural binding must not propagate arbitrary reflected
		// strings. Only the two fixed non-success outcomes are reportable.
		digest, planErr := p.Digest()
		if planErr == nil && r.ContractVersion == GuardedMigrationContractV1 &&
			r.PlanSHA256 == digest &&
			(r.Outcome == GuardedMigrationRefused || r.Outcome == GuardedMigrationUnknown) {
			return GuardedMigrationReceipt{Outcome: r.Outcome}, err
		}
		return GuardedMigrationReceipt{}, err
	}
	return r, nil
}

// Standard encoding/json accepts duplicate names, case-folded field aliases
// and null scalar values. Guarded wire objects require exact, one-time,
// explicit fields, including false booleans. Keep parsing diagnostics fixed
// and never echo untrusted bytes.
func decodeGuardedMigrationObject(raw []byte, dst any, fields []string) error {
	bad := func() error { return guardedMigrationInvalid("invalid guarded migration wire object") }
	if len(raw) == 0 || len(raw) > MaxGuardedMigrationWireBytes || !utf8.Valid(raw) {
		return bad()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return bad()
	}
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || !allowed[name] {
			return bad()
		}
		delete(allowed, name)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return bad()
		}
	}
	last, err := dec.Token()
	if err != nil || last != json.Delim('}') || len(allowed) != 0 {
		return bad()
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || json.Unmarshal(raw, dst) != nil {
		return bad()
	}
	return nil
}

func validGuardedMigrationDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value ||
		value == strings.Repeat("0", sha256.Size*2) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func guardedMigrationInvalid(reason string) error {
	return fmt.Errorf("%w: guarded migration: %s", ErrValidation, reason)
}
