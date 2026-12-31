package main

import (
	"flag"
	"fmt"
	"strings"
)

func runSecrets(args []string) error {
	if len(args) < 1 {
		return secretsUsage()
	}
	switch args[0] {
	case "detect":
		return runSecretsDetect(args[1:])
	case "get":
		return runSecretsGet(args[1:])
	case "set":
		return runSecretsSet(args[1:])
	case "delete":
		return runSecretsDelete(args[1:])
	case "export":
		return runSecretsExport(args[1:])
	case "list":
		return runSecretsList(args[1:])
	case "validate":
		return runSecretsValidate(args[1:])
	case "init":
		return runSecretsInit(args[1:])
	case "rotate":
		return runSecretsRotate(args[1:])
	case "sync":
		return runSecretsSync(args[1:])
	case "setup":
		// `secrets setup --plugin <name>` shells out to a separate
		// dispatcher that reads plugin.json required_secrets[]. The
		// env-name flow stays on runSecretsSetup.
		rest := args[1:]
		for _, a := range rest {
			if a == "--plugin" || strings.HasPrefix(a, "--plugin=") {
				return runSecretsSetupPlugin(rest)
			}
		}
		return runSecretsSetup(rest)
	case "list-orphans":
		return runSecretsListOrphans(args[1:])
	default:
		return secretsUsage()
	}
}

func secretsUsage() error {
	fmt.Fprintf(flag.CommandLine.Output(), `Usage: wfctl secrets <action> [options]

Manage application secrets lifecycle.

Actions:
  detect    Scan config for secret-like values and env var references
  set       Set a secret value (use --from-file for certificates/keys)
  get       Retrieve a single secret value
  list      List all declared secrets and their status
  delete    Remove a secret (idempotent)
  export    Emit all secrets in dotenv or shell-export format
  validate  Validate that all declared secrets are set in the provider
  init      Initialize secrets provider configuration
  rotate    Trigger rotation of a secret
  sync      Copy secret structure between environments
  setup     Interactively set all secrets for an environment
  list-orphans  List exact-name upstream credentials; delete one explicitly selected ID

Ad-hoc provider flags (set, get, list, delete, export):
  --provider  Override provider: keychain, env, aws
  --service   Service name / prefix for the selected provider

Examples:
  wfctl secrets detect --config app.yaml
  wfctl secrets set DATABASE_URL --value "postgres://..."
  wfctl secrets set TLS_CERT --from-file ./certs/server.crt
  wfctl secrets set --provider keychain --service myapp STRIPE_SECRET_KEY
  wfctl secrets get --provider keychain --service myapp STRIPE_SECRET_KEY
  wfctl secrets list --config app.yaml
  wfctl secrets list --provider env --service MYAPP_
  wfctl secrets delete --provider env MY_SECRET
  wfctl secrets export --provider keychain --service myapp --format dotenv
  wfctl secrets validate --config app.yaml
  wfctl secrets init --provider env --env staging
  wfctl secrets rotate DATABASE_URL --env production
  wfctl secrets sync --from staging --to production
  wfctl secrets setup --env local
  wfctl secrets setup --env production --auto-gen-keys
  wfctl secrets list-orphans --config infra.yaml --provider credential-provider --type infra.spaces_key --name app-key
  wfctl secrets list-orphans --config infra.yaml --provider credential-provider --type infra.spaces_key --name app-key --delete --id EXACT_LISTED_ID

list-orphans requires an explicit configured IaC provider and complete inventory
capability for the resource type. Name-only bulk deletion and --source are no
longer supported. Confirm that the exact listed credential is unused before
selecting it for deletion.
`)
	return fmt.Errorf("missing or unknown action")
}
