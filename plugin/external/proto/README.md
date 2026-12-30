# External Plugin Protobufs

Regenerate Go bindings from the repository root:

```sh
buf generate
```

`buf.yaml` and `buf.gen.yaml` pin the input path, generated output paths, and remote generator plugin versions.

## Resource lifecycle metadata

`ResourceState.lifecycle_json` (field 15) uses the same strict JSON format as
`IaCState.lifecycle_json` (field 14). An empty field means absent metadata.
Send only identifiers and completion evidence. Never include secret values.
The clients validate metadata on Plan and Import responses. The SDK validates
prior state before calling the native state-aware Update implementation.

The SDK registers the empty `ResourceLifecycleSupport` service for a
`ResourceDriverServer` implementing `interfaces.ResourceStateUpdater`.
Clients check the service registry before sending populated lifecycle metadata
in Plan, Update or wfctl ValidatePlan. Missing support causes local refusal.
Existing peers can still exchange states with absent metadata.

The marker describes Update decoding only. Providers must preserve the metadata
they need in their own Plan and Import implementations. Registration grants no
authority to change or delete resources.
