package module

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/GoCodeAlone/modular"
)

// dbQueryCacheEntry holds a cached query result with its expiry time.
type dbQueryCacheEntry struct {
	value     any // map[string]any for single mode, or list result map for list mode
	expiresAt time.Time
}

// DBQueryCachedStep executes a parameterized SQL SELECT and caches the result
// in an in-process, TTL-aware cache keyed by a template-resolved cache key.
// Concurrent pipeline executions are safe: access is protected by a read-write mutex.
type DBQueryCachedStep struct {
	name       string
	database   string
	query      string
	params     []string
	cacheKey   string
	cacheTTL   time.Duration
	scanFields []string
	mode       string // "single" or "list"
	app        modular.Application
	tmpl       *TemplateEngine

	mu    sync.RWMutex
	cache map[string]dbQueryCacheEntry
}

// NewDBQueryCachedStepFactory returns a StepFactory that creates DBQueryCachedStep instances.
func NewDBQueryCachedStepFactory() StepFactory {
	return func(name string, config map[string]any, app modular.Application) (PipelineStep, error) {
		database := configStringAlias(config, "database", "module")
		if database == "" {
			return nil, fmt.Errorf("db_query_cached step %q: 'database' is required", name)
		}

		query, _ := config["query"].(string)
		if query == "" {
			return nil, fmt.Errorf("db_query_cached step %q: 'query' is required", name)
		}

		// Safety: reject template expressions in SQL to prevent injection
		if strings.Contains(query, "{{") {
			return nil, fmt.Errorf("db_query_cached step %q: query must not contain template expressions (use params instead)", name)
		}

		cacheKey, _ := config["cache_key"].(string)
		if cacheKey == "" {
			return nil, fmt.Errorf("db_query_cached step %q: 'cache_key' is required", name)
		}

		cacheTTL := 5 * time.Minute
		if ttlStr, ok := config["cache_ttl"].(string); ok && ttlStr != "" {
			parsed, err := time.ParseDuration(ttlStr)
			if err != nil {
				return nil, fmt.Errorf("db_query_cached step %q: invalid 'cache_ttl' %q: %w", name, ttlStr, err)
			}
			if parsed <= 0 {
				return nil, fmt.Errorf("db_query_cached step %q: 'cache_ttl' must be > 0, got %q", name, ttlStr)
			}
			cacheTTL = parsed
		}

		params := configStringListAlias(config, "params", "args")

		var scanFields []string
		if sf, ok := config["scan_fields"]; ok {
			if list, ok := sf.([]any); ok {
				for _, item := range list {
					if s, ok := item.(string); ok {
						scanFields = append(scanFields, s)
					}
				}
			}
		}

		mode, _ := config["mode"].(string)
		mode = normalizeDBMode(mode)
		if mode == "" {
			mode = "single"
		}
		if mode != "single" && mode != "list" {
			return nil, fmt.Errorf("db_query_cached step %q: mode must be 'single' or 'list', got %q", name, mode)
		}

		return &DBQueryCachedStep{
			name:       name,
			database:   database,
			query:      query,
			params:     params,
			cacheKey:   cacheKey,
			cacheTTL:   cacheTTL,
			scanFields: scanFields,
			mode:       mode,
			app:        app,
			tmpl:       NewTemplateEngine(),
			cache:      make(map[string]dbQueryCacheEntry),
		}, nil
	}
}

// Name returns the step name.
func (s *DBQueryCachedStep) Name() string { return s.name }

// Execute checks the in-memory cache first; on a miss (or expiry) it queries
// the database, stores the result, and returns it.
func (s *DBQueryCachedStep) Execute(ctx context.Context, pc *PipelineContext) (*StepResult, error) {
	if s.app == nil {
		return nil, fmt.Errorf("db_query_cached step %q: no application context", s.name)
	}

	// Resolve the cache key template
	resolvedKey, err := s.tmpl.Resolve(s.cacheKey, pc)
	if err != nil {
		return nil, fmt.Errorf("db_query_cached step %q: failed to resolve cache_key template: %w", s.name, err)
	}
	key := fmt.Sprintf("%v", resolvedKey)

	// Check cache (read lock)
	s.mu.RLock()
	entry, found := s.cache[key]
	s.mu.RUnlock()

	if found && time.Now().Before(entry.expiresAt) {
		output := copyCacheValue(entry.value)
		output["cache_hit"] = true
		return &StepResult{Output: output}, nil
	}

	// Cache miss or expired — acquire write lock and double-check to prevent stampede
	s.mu.Lock()
	entry, found = s.cache[key]
	if found && time.Now().Before(entry.expiresAt) {
		// Another goroutine populated the cache while we were waiting for the lock
		output := copyCacheValue(entry.value)
		s.mu.Unlock()
		output["cache_hit"] = true
		return &StepResult{Output: output}, nil
	}
	// Evict expired entry (if any) to prevent unbounded memory growth
	if found {
		delete(s.cache, key)
	}
	s.mu.Unlock()

	// Query the database
	result, err := s.runQuery(ctx, pc)
	if err != nil {
		return nil, err
	}

	// Store in cache (write lock)
	s.mu.Lock()
	s.cache[key] = dbQueryCacheEntry{
		value:     copyCacheRaw(result),
		expiresAt: time.Now().Add(s.cacheTTL),
	}
	s.mu.Unlock()

	result["cache_hit"] = false
	return &StepResult{Output: result}, nil
}

// runQuery executes the SQL query and returns the result as a map.
func (s *DBQueryCachedStep) runQuery(ctx context.Context, pc *PipelineContext) (map[string]any, error) {
	svc, ok := s.app.SvcRegistry()[s.database]
	if !ok {
		return nil, fmt.Errorf("db_query_cached step %q: database service %q not found", s.name, s.database)
	}

	provider, ok := svc.(DBProvider)
	if !ok {
		return nil, fmt.Errorf("db_query_cached step %q: service %q does not implement DBProvider", s.name, s.database)
	}

	db := provider.DB()
	if db == nil {
		return nil, fmt.Errorf("db_query_cached step %q: database connection is nil", s.name)
	}

	var driver string
	if dp, ok := svc.(DBDriverProvider); ok {
		driver = dp.DriverName()
	}

	// Resolve template params
	resolvedParams := make([]any, len(s.params))
	for i, p := range s.params {
		resolved, err := s.tmpl.Resolve(p, pc)
		if err != nil {
			return nil, fmt.Errorf("db_query_cached step %q: failed to resolve param %d: %w", s.name, i, err)
		}
		resolvedParams[i] = resolved
	}

	query := normalizePlaceholders(s.query, driver)

	rows, err := db.QueryContext(ctx, query, resolvedParams...)
	if err != nil {
		return nil, fmt.Errorf("db_query_cached step %q: query failed: %w", s.name, databaseStatementError(ctx, db, err))
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("db_query_cached step %q: failed to get columns: %w", s.name, databaseStatementError(ctx, db, err))
	}

	// If scan_fields are specified, only keep those columns
	fieldSet := make(map[string]bool, len(s.scanFields))
	for _, f := range s.scanFields {
		fieldSet[f] = true
	}

	if s.mode == "list" {
		var results []map[string]any
		for rows.Next() {
			values := make([]any, len(columns))
			valuePtrs := make([]any, len(columns))
			for i := range values {
				valuePtrs[i] = &values[i]
			}

			if err := rows.Scan(valuePtrs...); err != nil {
				return nil, fmt.Errorf("db_query_cached step %q: scan failed: %w", s.name, databaseStatementError(ctx, db, err))
			}

			row := make(map[string]any, len(columns))
			for i, col := range columns {
				if len(fieldSet) > 0 && !fieldSet[col] {
					continue
				}
				val := values[i]
				if b, ok := val.([]byte); ok {
					row[col] = parseJSONBytesOrString(b)
				} else {
					row[col] = val
				}
			}
			results = append(results, row)
		}

		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("db_query_cached step %q: row iteration error: %w", s.name, databaseStatementError(ctx, db, err))
		}

		if results == nil {
			results = []map[string]any{}
		}

		return map[string]any{
			"rows":  results,
			"count": len(results),
		}, nil
	}

	// single mode — take only the first row
	output := make(map[string]any)
	for rows.Next() {
		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("db_query_cached step %q: scan failed: %w", s.name, databaseStatementError(ctx, db, err))
		}

		for i, col := range columns {
			if len(fieldSet) > 0 && !fieldSet[col] {
				continue
			}
			val := values[i]
			if b, ok := val.([]byte); ok {
				output[col] = parseJSONBytesOrString(b)
			} else {
				output[col] = val
			}
		}
		break
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db_query_cached step %q: row iteration error: %w", s.name, databaseStatementError(ctx, db, err))
	}

	// For pgx, confirm completion before caching the first row. A canceled
	// response may surface while draining the statement on Close.
	if isPGXDatabase(db) {
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("db_query_cached step %q: close rows: %w", s.name, databaseStatementError(ctx, db, err))
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("db_query_cached step %q: row iteration error: %w", s.name, databaseStatementError(ctx, db, err))
		}
	}
	return output, nil
}

// copyMap creates a shallow copy of a map.
func copyMap(m map[string]any) map[string]any {
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// copyCacheValue creates a shallow copy of a cached value for output.
// The cached value is always a map[string]any (either flat single-row or list-mode with rows/count).
func copyCacheValue(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return copyMap(m)
	}
	return make(map[string]any)
}

// copyCacheRaw creates a copy of the query result for cache storage.
func copyCacheRaw(m map[string]any) any {
	return copyMap(m)
}
