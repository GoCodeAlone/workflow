# Workflow bundles

A workflow bundle is a gzip-compressed tar archive. It starts with
`manifest.json` (format 1.0), followed by the current `workflow.yaml` and
the regular files listed in the manifest. Known asset directories and file
references in the workflow are included relative to its workspace. Runtime
`data/`, symbolic links, non-regular files, absolute paths, and parent-directory
references are not exported. Case aliases of excluded runtime and generated
archive paths are also excluded; distinct case-folding archive names (including
directory prefixes) and Windows trailing-dot/space aliases are rejected. An unsafe reference or entry fails export before
any archive is written; optional missing files remain omitted. Exports use the
same 10 MiB per-file and 100 MiB total uncompressed file size limits as imports.

For the V1 HTTP export endpoint, a stored workspace containing files must be a
dedicated directory below the server's configured data directory (or the
working directory when no data directory was configured), not the entire data
directory itself, the shared `workspaces/` container directory, or a
symbolic link to another location. For a workflow loaded
from a workflow.yaml at the data directory root, move the configuration and
its intended assets into a dedicated subdirectory and load that path again
before exporting. Workflows without a stored workspace can still export YAML
and manifest only. Trusted local library callers may use `Export` with their
own explicitly chosen workspace root; that does not permit references outside
that root.
