# Authored response contracts for wfctl api extract

The optional -response-contract flag accepts a partial OpenAPI-shaped JSON
document. It is an authored response subset, not a complete OpenAPI spec.
The command uses it after its existing inference and before opening the output.

    wfctl api extract -response-contract responses.json -output openapi.json config.yaml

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

Only authored responses are replaced. A property is optional unless listed in
required. An open nullable object makes no claim about its inner fields or
currency provenance. Authors are responsible for matching the real response.

Every target must match exactly one configured workflow route or HTTP pipeline
trigger and an existing generated response status. Paths are matched literally,
without query strings, fragments, normalization or route-pattern expansion.
Methods must be lowercase get, post, put, delete, patch or options. Statuses must
be exact three-digit values from 100 through 599; default and ranges are rejected.
This initial subset cannot add a status that inference did not generate.

A response supports description and optional application/json content with a
schema. Supported schema members are type, nullable, description, format,
properties, required and items. Types are object, array, string, number, integer
and boolean. Arrays require an items schema. Required names must be unique
declared properties. Format is supported only on strings and numeric types.

Other OpenAPI members are rejected, including references, components, headers,
links, examples, enums, composition and additionalProperties. No references,
includes or URLs are resolved. Duplicate JSON members, ambiguous route targets,
unknown fields, null schemas and trailing JSON are rejected. Input must be one
regular UTF-8 JSON file, at most 64 KiB with at most 32 nested value levels.
The flag may be supplied once; its input and output cannot be the same file.

All declarations are validated before any are applied and before output is
opened. Request schemas, other responses and operation metadata are preserved.
Without the flag, the existing inference and encoding path is unchanged.
