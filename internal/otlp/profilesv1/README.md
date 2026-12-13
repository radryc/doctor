# OTLP profiles (v1development) — vendored

Generated from `open-telemetry/opentelemetry-proto` (`opentelemetry/proto/profiles/v1development`
and `collector/profiles/v1development`) with `protoc-gen-go`.

The Go module `go.opentelemetry.io/proto/otlp` does not publish the profiles
package, and the proto package names are renamed to `strata.profiles.*` /
`strata.common.*` / `strata.resource.*` so they do not collide with the
traces/logs/metrics registrations in the global protobuf registry. The wire
format is unchanged.

Regenerate with:

```bash
protoc -I proto \
  --go_out=. --go_opt=module=github.com/radryc/doctor/internal/otlp/profilesv1 \
  ... strata/proto/{common,resource,profiles,collector}/...
```

The profiles protocol is **Alpha** upstream; pin the commit you generate from.
