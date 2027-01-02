package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Freeze caller-owned values before acquiring write authority. In particular,
// user-defined marshalers must never run under a store lock or in a transaction.
func prepareDLQEntry(src *DLQEntry) (*DLQEntry, []byte, error) {
	if src == nil {
		return nil, nil, fmt.Errorf("nil dlq entry")
	}
	entry := *src
	if entry.Status == "" {
		entry.Status = DLQStatusPending
	}
	if !validDLQStatus(entry.Status) {
		return nil, nil, ErrConflict
	}
	entry.OriginalEvent = bytes.Clone(src.OriginalEvent)
	// Only nil means absent. An empty, present event is not a JSON value.
	if entry.OriginalEvent != nil {
		if _, ok := parseDLQJSON(entry.OriginalEvent, false); !ok {
			return nil, nil, ErrConflict
		}
	}
	if src.ResolvedAt != nil {
		resolved := *src.ResolvedAt
		entry.ResolvedAt = &resolved
	}
	if src.Metadata == nil {
		return &entry, nil, nil
	}
	raw, err := json.Marshal(src.Metadata)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal dlq metadata: %w", err)
	}
	metadata, ok := parseDLQMetadata(raw)
	if !ok {
		return nil, nil, ErrConflict
	}
	entry.Metadata = metadata
	return &entry, raw, nil
}

func parseDLQMetadata(raw []byte) (map[string]any, bool) {
	v, ok := parseDLQJSON(raw, true)
	m, object := v.(map[string]any)
	return m, ok && object
}

// Both metadata maps have already been decoded from unambiguous JSON.
// Lifecycle fields (including status, timestamps and retry count) are excluded.
func sameDLQIntent(a, b *DLQEntry) bool {
	if a.PipelineName != b.PipelineName || a.StepName != b.StepName ||
		a.ErrorType != b.ErrorType || a.ErrorMessage != b.ErrorMessage ||
		a.MaxRetries != b.MaxRetries || !reflect.DeepEqual(a.Metadata, b.Metadata) {
		return false
	}
	if len(a.OriginalEvent) == 0 || len(b.OriginalEvent) == 0 {
		return reflect.DeepEqual(a.OriginalEvent, b.OriginalEvent)
	}
	left, ok := parseDLQJSON(a.OriginalEvent, false)
	if !ok {
		return false
	}
	right, ok := parseDLQJSON(b.OriginalEvent, false)
	return ok && reflect.DeepEqual(left, right)
}

func (s *InMemoryDLQStore) snapshot(src *DLQEntry) (*DLQEntry, error) {
	entry := *src
	if s.strictMetadata == nil {
		return &entry, nil
	}
	entry.OriginalEvent = bytes.Clone(src.OriginalEvent)
	if src.ResolvedAt != nil {
		resolved := *src.ResolvedAt
		entry.ResolvedAt = &resolved
	}
	metadata, err := cloneDLQMetadata(s.strictMetadata[src.ID])
	if err != nil {
		return nil, err
	}
	entry.Metadata = metadata
	return &entry, nil
}

func cloneDLQMetadata(src map[string]any) (map[string]any, error) {
	v, err := cloneDLQValue(reflect.ValueOf(src), make(map[dlqVisit]bool))
	if err != nil {
		return nil, err
	}
	return v.Interface().(map[string]any), nil
}

type dlqVisit struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

// No user methods are called here, including on reads under RLock.
// A custom Marshaler may hide cycles or private mutable state from JSON.
// Refuse values we cannot detach instead of returning aliases or changing type.
func cloneDLQValue(v reflect.Value, active map[dlqVisit]bool) (reflect.Value, error) {
	typ := v.Type()
	switch v.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(typ), nil
		}
		key := dlqVisit{typ: typ, ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			key.length = v.Len()
		}
		if active[key] {
			return reflect.Value{}, fmt.Errorf("cyclic dlq metadata: %v", typ)
		}
		active[key] = true
		defer delete(active, key)
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(typ), nil
		}
		child, err := cloneDLQValue(v.Elem(), active)
		if err != nil {
			return reflect.Value{}, err
		}
		if v.Kind() == reflect.Interface {
			return child, nil
		}
		ptr := reflect.New(typ.Elem())
		ptr.Elem().Set(child)
		return ptr.Convert(typ), nil
	case reflect.Map:
		out := reflect.MakeMapWithSize(typ, v.Len())
		for iter := v.MapRange(); iter.Next(); {
			k, err := cloneDLQValue(iter.Key(), active)
			if err != nil {
				return reflect.Value{}, err
			}
			item, err := cloneDLQValue(iter.Value(), active)
			if err != nil {
				return reflect.Value{}, err
			}
			out.SetMapIndex(k, item)
		}
		return out, nil
	case reflect.Array, reflect.Slice:
		var out reflect.Value
		if v.Kind() == reflect.Array {
			out = reflect.New(typ).Elem()
		} else {
			out = reflect.MakeSlice(typ, v.Len(), v.Len())
		}
		for i := 0; i < v.Len(); i++ {
			item, err := cloneDLQValue(v.Index(i), active)
			if err != nil {
				return reflect.Value{}, err
			}
			out.Index(i).Set(item)
		}
		return out, nil
	case reflect.Struct:
		if typ == reflect.TypeFor[time.Time]() {
			return v, nil
		}
		out := reflect.New(typ).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if !out.Field(i).CanSet() {
				if !dlqValueOnly(field) {
					return reflect.Value{}, fmt.Errorf("opaque dlq metadata field: %v.%s", typ, typ.Field(i).Name)
				}
				continue
			}
			item, err := cloneDLQValue(field, active)
			if err != nil {
				return reflect.Value{}, err
			}
			out.Field(i).Set(item)
		}
		return out, nil
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return reflect.Value{}, fmt.Errorf("unsupported dlq metadata: %v", typ)
	default:
		return v, nil
	}
}

// Unexported fields can be copied with their containing struct only when
// doing so cannot share mutable storage with the caller.
func dlqValueOnly(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if !dlqValueOnly(v.Index(i)) {
				return false
			}
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return true
		}
		for i := 0; i < v.NumField(); i++ {
			if !dlqValueOnly(v.Field(i)) {
				return false
			}
		}
	case reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return v.IsNil()
	}
	return true
}

func parseDLQJSON(raw []byte, metadata bool) (any, bool) {
	if !json.Valid(raw) || !utf8.Valid(raw) || !validDLQEscapes(raw, metadata) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return readDLQValue(d)
}

// encoding/json silently substitutes U+FFFD for unpaired surrogates. Check
// escape pairs after json.Valid has established syntax and escape lengths.
func validDLQEscapes(raw []byte, metadata bool) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		// Marshal escapes invalid Go strings (including map keys) this way.
		// The same escape from legacy/custom metadata is ambiguous. A
		// genuine UTF-8 replacement character remains representable.
		if metadata && code == utf8.RuneError {
			return false
		}
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func readDLQValue(d *json.Decoder) (any, bool) {
	token, err := d.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		obj := make(map[string]any)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, exists := obj[name]; exists {
				return nil, false
			}
			child, ok := readDLQValue(d)
			if !ok {
				return nil, false
			}
			obj[name] = child
		}
		_, err = d.Token()
		return obj, err == nil
	case json.Delim('['):
		arr := make([]any, 0)
		for d.More() {
			child, ok := readDLQValue(d)
			if !ok {
				return nil, false
			}
			arr = append(arr, child)
		}
		_, err = d.Token()
		return arr, err == nil
	}
	if n, ok := token.(json.Number); ok {
		return json.Number(dlqDecimal(n.String())), true
	}
	return token, true
}

// Compare decimal significands and signed exponents without expanding powers
// of ten, even when the JSON exponent exceeds machine integer range.
func dlqDecimal(s string) string {
	var exponent big.Int
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exponent.SetString(s[i+1:], 10)
		s = s[:i]
	}
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign = "-"
		s = s[1:]
	}
	integer, fraction, _ := strings.Cut(s, ".")
	digits := strings.TrimLeft(integer+fraction, "0")
	if digits == "" {
		return "0"
	}
	mantissa := strings.TrimRight(digits, "0")
	exponent.Add(&exponent, big.NewInt(int64(len(digits)-len(mantissa)-len(fraction))))
	return sign + mantissa + "e" + exponent.String()
}
