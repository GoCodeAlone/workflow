package config

import (
	"bytes"
	"io"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// AdmitWfctlLockBytes accepts exactly one manifest and one lock document.
// The caller supplies independent policy, receipt and target through a.
// No files are opened. Keep the input slices stable until admission returns.
func AdmitWfctlLockBytes(manifest, lock []byte, a WfctlLockAdmission) (*WfctlLockPlan, error) {
	r, err := a.approvedReceipt()
	if err != nil {
		return nil, err
	}
	var m WfctlManifest
	var l WfctlLockfile
	if !lockDocument(manifest, &m) || !lockDocument(lock, &l) {
		return nil, ErrWfctlLockInput
	}
	plan, err := r.admit(m, l, a.Policy)
	if err != nil {
		return nil, err
	}
	plan.digests.RawManifest = lockBytesDigest(manifest)
	plan.digests.RawLock = lockBytesDigest(lock)
	return plan, nil
}

// Inspect structure before map conversion, then use the existing typed
// schemas with KnownFields enabled. Legacy path loaders stay permissive.
func lockDocument(data []byte, dst any) bool {
	if !utf8.Valid(data) {
		return false
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if dec.Decode(&doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode ||
		!lockNode(doc.Content[0], 0) || dec.Decode(new(yaml.Node)) != io.EOF {
		return false
	}
	typed := yaml.NewDecoder(bytes.NewReader(data))
	typed.KnownFields(true)
	return typed.Decode(dst) == nil
}

func lockNode(n *yaml.Node, depth int) bool {
	if n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 || depth > 12 {
		return false
	}
	switch n.Kind {
	case yaml.MappingNode:
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" || k.Anchor != "" || k.Style&yaml.TaggedStyle != 0 || k.Value == "" || seen[k.Value] {
				return false
			}
			seen[k.Value] = true
			if depth == 0 && k.Value == "version" {
				if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || v.Value != "1" || v.Anchor != "" || v.Style&yaml.TaggedStyle != 0 {
					return false
				}
				continue
			}
			if depth == 0 && k.Value == "generated_at" && v.ShortTag() == "!!timestamp" && v.Anchor == "" && v.Style&yaml.TaggedStyle == 0 {
				continue
			}
			if !lockNode(v, depth+1) {
				return false
			}
		}
		return true
	case yaml.SequenceNode:
		for _, v := range n.Content {
			if !lockNode(v, depth+1) {
				return false
			}
		}
		return true
	case yaml.ScalarNode:
		return n.ShortTag() == "!!str" && n.Value != ""
	default:
		return false
	}
}
