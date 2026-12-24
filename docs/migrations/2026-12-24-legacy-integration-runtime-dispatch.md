# Legacy integration runtime dispatch migration

The engine's generic `TriggerWorkflow(ctx, "integration", action, data)`
dispatch no longer interprets incoming event or HTTP data as an executable
integration plan. This prevents an untrusted request from selecting a connector,
action, SQL statement, table, condition, or retry plan. Such dispatch returns
a validation error rather than attempting to run a connector.

Previously, the legacy integration handler validated `workflows.integration`
connector/step configuration but never retained an executable authored plan.
Its generic runtime path instead decoded `steps`, `connector` and action input
from request data and required an application-context value that the normal
engine did not provide. Connector configuration and validation are preserved;
this change does not activate that incomplete execution path.

If a Go application invoked that legacy method using its own runtime map,
migrate to the explicit typed `IntegrationWorkflowHandler.ExecuteIntegrationWorkflow`
API with a **trusted, code-authored** `[]IntegrationStep` and registry. Do not
construct executable step definitions or SQL from untrusted request data. Keep
SQL text and connector/action selection in the trusted plan; supply untrusted
values as database arguments. The lower-level `WorkflowDatabase.Query` and
`Execute` methods continue to accept SQL and separately bound arguments from
trusted Go code.

For declarative applications, configure a normal named pipeline and use a
literal SQL statement with bound parameters. For example, with an existing
`database.workflow` module named `db`:

```yaml
pipelines:
  item-lookup:
    trigger:
      type: http
      config:
        path: /items/lookup
        method: POST
    steps:
      - name: parse
        type: step.request_parse
        config:
          parse_body: true
      - name: lookup
        type: step.db_query
        config:
          database: db
          mode: single
          query: SELECT id, title FROM items WHERE id = $1
          params:
            - '{{ .body.id }}'
      - name: respond
        type: step.json_response
        config:
          status: 200
          body_from: steps.lookup.row
```

This illustrates statement/parameter separation, not a complete authorization
policy. Apply the application's existing authentication, tenant and authorization
checks before accessing records. The same rule applies to authored
`step.db_exec` mutations. Do not accept SQL text or executable step definitions
as public input, or use a runtime string as an SQL template.

The normal configured pipeline, bound SQL, and trusted typed Go APIs are
unchanged. Direct callers that intentionally relied on the legacy runtime-map
dispatcher must migrate; its insecure former behavior is not retained by an
opt-in flag.
