package module

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/GoCodeAlone/workflow/pkg/sqlpool"
)

// NewConfiguredWorkflowDatabase creates the registered database.workflow
// module from its configuration map. ModuleFactory cannot return an error,
// so invalid supplied options are retained and refused by Init/Open/Start.
func NewConfiguredWorkflowDatabase(name string, raw map[string]any) *WorkflowDatabase {
	config, err := decodeDatabaseConfig(raw)
	db := NewWorkflowDatabase(name, config)
	db.configErr = err
	return db
}

func configFieldError(field, reason string) error {
	return &sqlpool.ConfigError{Field: field, Reason: reason}
}

func optionalString(raw map[string]any, key string, target *string) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return configFieldError(key, "must be a string")
	}
	*target = s
	return nil
}

func parsePoolInteger(value any) (int, bool) {
	if n, ok := value.(json.Number); ok {
		v, err := strconv.ParseInt(string(n), 10, strconv.IntSize)
		if err != nil || v < 0 {
			return 0, false
		}
		return int(v), true
	}
	if value == nil {
		return 0, false
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := v.Int()
		if n < 0 || n > int64(math.MaxInt) {
			return 0, false
		}
		return int(n), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n := v.Uint()
		if n > uint64(math.MaxInt) {
			return 0, false
		}
		return int(n), true
	case reflect.Float32, reflect.Float64:
		n := v.Float()
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n != math.Trunc(n) || n >= math.Exp2(strconv.IntSize-1) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func optionalPoolInteger(raw map[string]any, key string, target *int) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	n, ok := parsePoolInteger(v)
	if !ok {
		return configFieldError(key, "must be a nonnegative integer in platform range")
	}
	*target = n
	return nil
}

func decodeDatabaseConfig(raw map[string]any) (DatabaseConfig, error) {
	var cfg DatabaseConfig
	for _, f := range []struct {
		key    string
		target *string
	}{{"driver", &cfg.Driver}, {"dsn", &cfg.DSN}, {"migrationsDir", &cfg.MigrationsDir}} {
		if err := optionalString(raw, f.key, f.target); err != nil {
			return cfg, err
		}
	}
	for _, f := range []struct {
		key    string
		target *int
	}{{"maxOpenConns", &cfg.MaxOpenConns}, {"maxIdleConns", &cfg.MaxIdleConns}} {
		if err := optionalPoolInteger(raw, f.key, f.target); err != nil {
			return cfg, err
		}
	}
	if value, ok := raw["connMaxLifetime"]; ok {
		switch v := value.(type) {
		case time.Duration:
			cfg.ConnMaxLifetime = v
		case string:
			d, err := time.ParseDuration(v)
			if err != nil {
				return cfg, configFieldError("connMaxLifetime", "must be a valid duration string")
			}
			cfg.ConnMaxLifetime = d
		default:
			return cfg, configFieldError("connMaxLifetime", "must be a duration string")
		}
		if cfg.ConnMaxLifetime < 0 {
			return cfg, configFieldError("connMaxLifetime", "must be nonnegative")
		}
	}
	if value, ok := raw["tls"]; ok {
		tlsRaw, ok := value.(map[string]any)
		if !ok {
			return cfg, configFieldError("tls", "must be a mapping")
		}
		for k := range tlsRaw {
			if k != "mode" && k != "ca_file" {
				return cfg, configFieldError("tls", "unsupported field")
			}
		}
		if err := optionalString(tlsRaw, "mode", &cfg.TLS.Mode); err != nil {
			return cfg, err
		}
		if err := optionalString(tlsRaw, "ca_file", &cfg.TLS.CAFile); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}
