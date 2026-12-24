# Company-scoped audit records (PostgreSQL V1 API)

`GET /api/v1/companies/{id}/audit` requires the existing admin/owner role
on the exact company ID. The server supplies that ID as a mandatory store
filter and checks returned rows' internal scope before serializing them.
An organization uses its own company-table ID, not its parent or siblings.
The internal scope column is intentionally not a new API response field.

Migration `011_audit_company_scope` adds a nullable `company_id` to
`audit_log` and a company/time lookup index using the existing transactional
migration runner. It retains every historical record. Only legacy entries
whose resource type and ID identify an existing company or organization are
backfilled. Old project/workflow rows may refer to resources whose ancestry
has changed, and therefore remain unscoped. No scope is inferred from actor
membership or event details.

New PostgreSQL audit records derive scope in the same insert statement from
the authoritative company, organization, project or workflow resource. Unknown
or deleted resources are recorded without scope. A later reassignment/deletion
does not change scope on earlier entries. Records inserted by an older writer
without the new column remain valid but unscoped. Existing internal library
queries without a company filter can still access all records; no HTTP global
audit route is added. Custom audit store implementations must populate trusted
scope and honor the company filter or those entries will not appear in this
company endpoint.

The migration is additive, so an older writer can coexist during schema
upgrade. Do not roll back the HTTP server to an unpatched version that exposes
unscoped audit queries to company admins. The historical data is retained for
separately authorized internal review rather than guessed into tenant scopes.
