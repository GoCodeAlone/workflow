# Read-only module graph inspection

Use `schema.ReadModuleGraph(data, declarations...)` on one YAML document.
Supply the original `*schema.ModuleSchema` declarations before registration.
A registry map may already have replaced a competing declaration. The reader
cannot recover that history. It returns a graph alone, or nil when absent.
It does not validate unrelated workflow sections or resolve imports.

The optional `moduleGraph` object requires `version: module-graph/v1` and
a nonempty `edges` list. Each edge contains exactly five nonblank strings,
`kind`, `source`, `output`, `target` and `input`. Results sort by those fields.
Declare case-sensitive `handleId` values on the corresponding service outputs
and inputs. Labels can change independently. Every `conditional` edge must
match the source's branch key and destination. Every `dependency` must match
one target `dependsOn` entry. Both projections must be complete.

Keep existing documents unnamed. Ordinary config loading, validation,
hashing, reload and export refuse named graphs. Workflow and database
loaders still apply only the first YAML document. They reject a top-level
`moduleGraph` in later parseable documents too, including null.
Raw pointer decoders can treat
explicit null as absent. Use Workflow loaders for presence checks. Older
readers can silently discard metadata. No writer, runtime, SDK, editor
bundle or downgrade negotiation is enabled. Use keyed Go literals for
`WorkflowConfig` and `ServiceIODef` when migrating.
