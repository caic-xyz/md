# Pending md release notes

- The `bun`, `go-mod`, `npm`, `pip`, `pnpm`, and `uv` caches ask the host toolchain where they
  keep their caches (`bun pm cache`, `go env GOMODCACHE`, `npm config get cache`,
  `pip cache dir` with a `pip3` fallback, `pnpm store path`, `uv cache dir`) instead of assuming
  default locations, so hosts with custom configuration (`PNPM_HOME`, `.npmrc`, `GOPATH`,
  `UV_CACHE_DIR`, ...) get their real caches baked in. macOS hosts now get the pnpm store in
  their specialized images. A tool that is not installed keeps the cache's default path.
- Library: `md.WellKnownCaches` is a function, so host-specific cache paths resolve lazily per
  call. Upgrade: `caches, err := md.WellKnownCaches(ctx)`. The table is best-effort: `err`
  reports host probes that failed unexpectedly and the table stays usable with the degraded
  entries at their default paths; a host without a toolchain is not an error.
