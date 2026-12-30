// Package iaclifecycle shares the strict lifecycle wire format used by
// the IaC state backend and typed resource drivers.
package iaclifecycle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

// RequireSupport prevents older peers from silently discarding lifecycle evidence.
func RequireSupport(advertised bool, states ...*pb.ResourceState) error {
	if !advertised {
		for _, state := range states {
			if len(state.GetLifecycleJson()) != 0 {
				return fmt.Errorf("%w: provider lacks resource lifecycle support", interfaces.ErrValidation)
			}
		}
	}
	return nil
}

// Encode preserves absence as an empty wire field, never a JSON null.
func Encode(lifecycle *interfaces.ResourceLifecycle) ([]byte, error) {
	if lifecycle == nil {
		return nil, nil
	}
	if err := validate(lifecycle); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(lifecycle)
	if err != nil {
		return nil, invalid()
	}
	return payload, nil
}

func invalid() error {
	// Decoder errors can contain payload field names; never propagate them.
	return fmt.Errorf("%w: invalid IaC state lifecycle metadata", interfaces.ErrValidation)
}

func validIdentifier(value string) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

func validate(lifecycle *interfaces.ResourceLifecycle) error {
	if lifecycle == nil {
		return nil
	}
	if !validIdentifier(lifecycle.Generation) {
		return invalid()
	}
	switch lifecycle.Phase {
	case interfaces.ResourcePhaseActive, interfaces.ResourcePhaseSecretRoutingPending,
		interfaces.ResourcePhaseCloudDeletePending, interfaces.ResourcePhaseCloudDeletedSecretCleanupPending:
	default:
		return invalid()
	}
	for _, secret := range lifecycle.Secrets {
		if !validIdentifier(secret.Key) || !validIdentifier(secret.Provider) ||
			!validIdentifier(secret.Scope) || (secret.Store != "" && !validIdentifier(secret.Store)) {
			return invalid()
		}
		// Unprefixed environment providers and the default provider namespace
		// legitimately have no subject. Scoped stores require their identity.
		if secret.Subject == "" {
			if secret.Scope != "process" && secret.Scope != "default" {
				return invalid()
			}
		} else if !validIdentifier(secret.Subject) {
			return invalid()
		}
	}
	return nil
}

// Decode accepts absent metadata and rejects malformed or unknown fields.
func Decode(payload []byte) (*interfaces.ResourceLifecycle, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	if !utf8.Valid(payload) {
		return nil, invalid()
	}
	var lifecycle interfaces.ResourceLifecycle
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&lifecycle); err != nil {
		return nil, invalid()
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, invalid()
	}
	// encoding/json accepts null into scalar fields as their zero value.
	// Lifecycle metadata requires concrete typed values, including evidence.
	decoder = json.NewDecoder(bytes.NewReader(payload))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil || token == nil {
			return nil, invalid()
		}
	}
	if err := validate(&lifecycle); err != nil {
		return nil, err
	}
	return &lifecycle, nil
}
