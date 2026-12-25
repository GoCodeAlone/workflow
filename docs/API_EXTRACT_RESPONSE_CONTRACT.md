# Authored response contracts for OpenAPI extraction

The optional `-response-contract` flag on `wfctl api extract` (and the
corresponding exported Go API in `module`) accepts a partial OpenAPI-shaped
JSON document. It is an authored response subset, not a complete OpenAPI spec.
The contract is applied after existing inference and before opening or writing
the output.

    wfctl api extract -response-contract responses.json -output openapi.json config.yaml
    wfctl api extract -format yaml -response-contract responses.json -output openapi.yaml config.yaml

For example:

~~~json
{
  "openapi": "3.0.3",
  "paths": {
    "/products/preview": {
      "post": {
        "responses": {
          "200": {
            "description": "Product preview",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "currency_evidence": {"type": "object", "nullable": true}
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}
~~~

## Contract Rules

Only authored responses are replaced. A property is optional unless listed in
`required`. An open nullable object makes no claim about its inner fields or
currency provenance. Authors are responsible for matching the real response.

Every target must match exactly one configured workflow route or HTTP pipeline
trigger and an existing generated response status. Paths are matched literally,
without query strings, fragments, normalization or route-pattern expansion.
Methods must be lowercase `get`, `post`, `put`, `delete`, `patch` or `options`.
Statuses must be exact three-digit values from `100` through `599`; `default`
and ranges are rejected. This initial subset cannot add a status that inference
did not generate.

A response supports `description` and optional `application/json` content with
a `schema`. Supported schema members are `type`, `nullable`, `description`,
`format`, `properties`, `required` and `items`. Types are `object`, `array`,
`string`, `number`, `integer` and `boolean`. Arrays require an `items` schema.
`required` names must be unique declared properties. `format` is supported only
on strings and numeric types.

Other OpenAPI members are rejected, including references (`$ref`),
`components`, `headers`, `links`, `examples`, `enum`, composition
(`oneOf`/`anyOf`/`allOf`) and `additionalProperties`. No references, includes
or URLs are resolved. Duplicate JSON members, ambiguous route targets, unknown
fields, null schemas and trailing JSON are rejected. Input must be one regular
UTF-8 JSON file (nonregular inputs such as directories or FIFOs are rejected
without blocking), at most 64 KiB with at most 32 nested value levels. The flag
may be supplied once; its input and output cannot alias the same file (including
same path, hardlinks, or symlinks), and authored file output is published
atomically via a private (`0600`, subject to the process umask) sibling
temporary file and rename so permissions are never widened on existing files or
under restrictive umasks.

All declarations are validated before any are applied and before output is
published. Request schemas, other responses and operation metadata are
preserved. Without `-response-contract`, the existing inference and encoding
path for `GET`, `POST`, `PUT`, `DELETE`, and `PATCH` routes is unchanged;
HTTP `OPTIONS` routes in pipeline and combined specs are now also emitted
consistently (see below).

## Supported Entrypoints

- **CLI (`wfctl api extract`):** Pass `-response-contract <path>` with either
  `-format json` or `-format yaml`, writing to `-output <file>` or `stdout`,
  and with either `-include-schemas=true` (default) or `-include-schemas=false`.
- **Go library (`module`):** Programmatic callers using `module.OpenAPIGenerator`
  can call `(*module.OpenAPIGenerator).ApplyResponseContract` or
  `(*module.OpenAPIGenerator).ApplyResponseContractFile` after building the spec
  (and after `ApplySchemas`, if used). These generator methods read any file
  outside the lock, validate against a copy-on-write snapshot, and swap the
  published spec under lock so concurrent `GetSpec()`, `ServeJSON`, and
  `ServeYAML` readers remain race-free. Lower-level
  `module.ApplyOpenAPIResponseContract` and
  `module.ApplyOpenAPIResponseContractFile` mutate the caller's `*OpenAPISpec`
  in place and require external synchronization if that pointer is shared across
  goroutines.

## Compatibility & Intentional Boundaries

- **Existing `GET`/`POST`/`PUT`/`DELETE`/`PATCH` no-flag output preserved:**
  Omitting `-response-contract` keeps existing JSON/YAML output unchanged for
  `GET`, `POST`, `PUT`, `DELETE`, and `PATCH` routes, and requires no workflow
  YAML schema or syntax changes.
- **Intentional `OPTIONS` behavior fix (affects no-flag output when `OPTIONS`
  routes are present):** Previously, `OpenAPIGenerator.BuildSpec` recorded
  `OPTIONS` operations for workflow routes, while `BuildSpecFromRoutes` and
  `ApplySchemas` silently dropped `OPTIONS` when building pipeline or combined
  specs (including `wfctl api extract` on configs with HTTP pipelines).
  `OPTIONS` operations are now preserved consistently across `BuildSpec`,
  `BuildSpecFromRoutes`, and `ApplySchemas`. Configs without HTTP `OPTIONS`
  routes are unaffected; configs that define HTTP `OPTIONS` routes in pipelines
  or combined workflow+pipeline specs will now emit those `options` operations
  in extracted JSON/YAML specs even when `-response-contract` is omitted.
- **Migration / versioning note for golden tests:** Because this is a bug fix
  in default extraction rather than a schema-breaking change, existing workflow
  configs need no edits; however, downstream snapshot or golden tests for
  configs containing HTTP `OPTIONS` routes should be regenerated to include the
  newly emitted `options` operations after upgrading.
- **No implicit runtime filesystem loading:** The runtime `openapi.generator`
  module (`/api/openapi.json` and `/api/openapi.yaml`) and the read-only MCP
  `api_extract` tool do not implicitly read response-contract files from disk.
  Go applications embedding `module.OpenAPIGenerator` that want authored
  response overrides at runtime should call `gen.ApplyResponseContract(cfg, data)`
  explicitly with trusted bytes after `BuildSpec`/`ApplySchemas`.
- **Offline extraction only:** Authored response contracts override the
  generated OpenAPI document; they do not alter HTTP runtime serialization or
  validate live responses.

## Migrating from Hand-Edited Specs or Inferred-Only Responses

1. Run `wfctl api extract -output openapi.json config.yaml` to inspect the
   inferred baseline and confirm the exact literal paths, lowercase methods,
   and generated status codes.
2. Move only the responses that inference cannot accurately derive (for example,
   endpoints with early error branches or responses produced via
   `step.workflow_call`) into a separate authored response-contract JSON file
   using the subset above.
3. Update build/CI extraction commands to pass `-response-contract <file>`
   (with `-format json` or `-format yaml`) and stop hand-editing the generated
   OpenAPI artifact.
4. Keep the contract file under version control alongside the workflow YAML
   config so invalid targets or schema drift fail extraction before overwriting
   the existing OpenAPI output.
