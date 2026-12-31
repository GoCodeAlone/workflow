package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

var orphansStdout io.Writer = os.Stdout

// runSecretsListOrphans lists exact-name upstream credentials through a
// single configured IaC provider and its declared complete typed inventory.
// Listing matching names is not proof that any credential is unused.
// Deletion requires one explicit ID from that inventory and a fresh
// matching typed Read; a provider error is not retried.
func runSecretsListOrphans(args []string) error {
	fs := flag.NewFlagSet("secrets list-orphans", flag.ContinueOnError)
	var configFile string
	fs.StringVar(&configFile, "config", "", "IaC configuration (default: infra.yaml or config/infra.yaml)")
	fs.StringVar(&configFile, "c", "", "IaC configuration (short for --config)")
	envName := fs.String("env", "", "Environment name for config resolution")
	pluginDir := fs.String("plugin-dir", "", "Plugin directory")
	provider := fs.String("provider", "", "Exact configured iac.provider module name (required)")
	resourceType := fs.String("type", "", "Exact provider resource type (required)")
	name := fs.String("name", "", "Filter by exact credential name (required)")
	id := fs.String("id", "", "Exact provider ID from the inventory (requires --delete)")
	doDelete := fs.Bool("delete", false, "Delete one explicitly selected ID after fresh read (default: list only)")
	fs.String("source", "", "Deprecated; use --provider and --type")
	if err := fs.Parse(args); err != nil {
		return err
	}
	legacy, idSet := false, false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "source" {
			legacy = true
		}
		if f.Name == "id" {
			idSet = true
		}
	})
	if legacy {
		return errors.New("list-orphans: --source is no longer supported; configure an IaC provider and use --provider and --type")
	}
	if fs.NArg() != 0 || !validOrphanIdentity(*provider) || !validOrphanIdentity(*resourceType) || !validOrphanIdentity(*name) {
		return errors.New("list-orphans: exact --provider, --type and --name are required")
	}
	if (*doDelete && (!idSet || !validOrphanIdentity(*id))) || (!*doDelete && idSet) {
		return errors.New("list-orphans: --delete requires one exact --id; --id requires --delete")
	}
	prev := currentInfraPluginDir
	currentInfraPluginDir = *pluginDir
	defer func() { currentInfraPluginDir = prev }()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	adapter, closer, err := loadOrphanProvider(ctx, fs, configFile, *envName, *provider)
	if err != nil {
		return err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	if err := requireCompleteOrphanInventory(ctx, adapter, *resourceType, *doDelete); err != nil {
		return err
	}
	enum := adapter.Enumerator()
	if enum == nil {
		return errors.New("list-orphans: provider has no typed inventory")
	}
	driver := adapter.ResourceDriverClient()
	if *doDelete && driver == nil {
		return errors.New("list-orphans: provider has no typed resource driver")
	}
	resp, err := enum.EnumerateAll(ctx, &pb.EnumerateAllRequest{ResourceType: *resourceType})
	if err != nil || resp == nil || ctx.Err() != nil {
		return errors.New("list-orphans: complete inventory unavailable")
	}
	seen := make(map[string]bool)
	var matches []*pb.ResourceOutput
	var selected *pb.ResourceOutput
	for _, row := range resp.GetOutputs() {
		if row == nil || row.GetType() != *resourceType || !validOrphanIdentity(row.GetName()) || !validOrphanIdentity(row.GetProviderId()) || seen[row.GetProviderId()] {
			return errors.New("list-orphans: ambiguous typed inventory")
		}
		seen[row.GetProviderId()] = true
		if row.GetName() == *name {
			matches = append(matches, row)
			if row.GetProviderId() == *id {
				selected = row
			}
		}
	}
	if ctx.Err() != nil {
		return errors.New("list-orphans: complete inventory unavailable")
	}
	if !*doDelete {
		fmt.Fprintf(orphansStdout, "found %d candidate(s) named %q (not evidence of non-use):\n", len(matches), *name)
		for _, row := range matches {
			fmt.Fprintf(orphansStdout, "  id=%q\n", row.GetProviderId())
		}
		fmt.Fprintln(orphansStdout, "list only; to remove a confirmed unused credential, select its exact --id with --delete")
		return nil
	}
	if selected == nil {
		return errors.New("list-orphans: exact ID not present under requested name")
	}
	ref := &pb.ResourceRef{Name: selected.GetName(), Type: selected.GetType(), ProviderId: selected.GetProviderId()}
	read, err := driver.Read(ctx, &pb.ResourceReadRequest{ResourceType: *resourceType, Ref: ref})
	if err != nil || read == nil || read.GetOutput() == nil || ctx.Err() != nil {
		return errors.New("list-orphans: exact credential read unavailable; no delete attempted")
	}
	live := read.GetOutput()
	if live.GetName() != ref.GetName() || live.GetType() != ref.GetType() || live.GetProviderId() != ref.GetProviderId() {
		return errors.New("list-orphans: exact credential identity changed; no delete attempted")
	}
	if ctx.Err() != nil {
		return errors.New("list-orphans: read expired; no delete attempted")
	}
	if deleted, err := driver.Delete(ctx, &pb.ResourceDeleteRequest{ResourceType: *resourceType, Ref: ref}); err != nil || deleted == nil || ctx.Err() != nil {
		return errors.New("list-orphans: delete result unconfirmed; inspect through provider before any further action")
	}
	fmt.Fprintf(orphansStdout, "provider accepted delete for id=%q (absence not independently verified)\n", ref.GetProviderId())
	return nil
}

// IDs remain opaque provider-owned identifiers, not paths, commands or
// vendor-specific formats. Reject empty or control-bearing display values.
func validOrphanIdentity(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) == -1
}

// loadOrphanProvider deliberately does not use the best-effort multi-provider
// cleanup loader: it would skip a configured provider when discovery fails.
func loadOrphanProvider(ctx context.Context, fs *flag.FlagSet, file, env, name string) (*typedIaCAdapter, io.Closer, error) {
	resolved, err := resolveInfraConfig(fs, file)
	if err != nil {
		return nil, nil, errors.New("list-orphans: IaC config unavailable")
	}
	cfg, err := config.LoadFromFile(resolved)
	if err != nil {
		return nil, nil, errors.New("list-orphans: IaC config invalid")
	}
	var modCfg map[string]any
	count := 0
	for i := range cfg.Modules {
		m := &cfg.Modules[i]
		if m.Name != name {
			continue
		}
		count++
		if m.Type != "iac.provider" {
			continue
		}
		if env != "" {
			r, ok := m.ResolveForEnv(env)
			if !ok {
				continue
			}
			modCfg = config.ExpandEnvInMapPreservingKeys(r.Config, infraPreserveKeys)
		} else {
			modCfg = config.ExpandEnvInMapPreservingKeys(m.Config, infraPreserveKeys)
		}
	}
	if count != 1 || modCfg == nil {
		return nil, nil, errors.New("list-orphans: configured provider missing, disabled or ambiguous")
	}
	typ, ok := modCfg["provider"].(string)
	if !ok || !validOrphanIdentity(typ) {
		return nil, nil, errors.New("list-orphans: configured provider type invalid")
	}
	p, closer, err := resolveIaCProvider(ctx, typ, modCfg)
	adapter, ok := p.(*typedIaCAdapter)
	if err != nil || !ok || adapter == nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, nil, errors.New("list-orphans: configured typed provider unavailable")
	}
	return adapter, closer, nil
}

func requireCompleteOrphanInventory(ctx context.Context, adapter *typedIaCAdapter, typ string, del bool) error {
	capsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	caps, err := adapter.CapabilitiesWithContext(capsCtx)
	if err != nil || caps == nil || capsCtx.Err() != nil {
		return errors.New("list-orphans: provider capabilities unavailable")
	}
	count := 0
	ops := make(map[string]int)
	for _, decl := range caps.GetCapabilities() {
		if decl == nil {
			return errors.New("list-orphans: invalid capability declaration")
		}
		if decl.GetResourceType() != typ {
			continue
		}
		count++
		for _, op := range decl.GetOperations() {
			ops[op]++
		}
	}
	if count != 1 || ops[interfaces.IaCOperationEnumerateAllComplete] != 1 ||
		(del && (ops["read"] != 1 || ops["delete"] != 1)) {
		return errors.New("list-orphans: resource type has not declared complete authoritative enumeration and required operations")
	}
	return nil
}
