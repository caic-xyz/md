# Pending md release notes

- A base image pull that makes no progress, for example when the container runtime cannot reach the
  registry, no longer blocks every later launch and build. A pull with a local copy to fall back on
  stops after 5 minutes and the build uses the local copy. A registry manifest query stops after
  30 seconds. A first pull with no local copy is still limited only by the caller's context.
- Library: a launch, fork, warmup, prune, or `BuildImage` that waits behind another operation of
  the same `Client` now returns when its context ends, and prints a wait notice unless quiet.
- The `bun`, `go-mod`, `npm`, `pip`, `pnpm`, and `uv` caches ask the host toolchain where they
  keep their caches (`bun pm cache`, `go env GOMODCACHE`, `npm config get cache`,
  `pip cache dir` with a `pip3` fallback, `pnpm store path`, `uv cache dir`) instead of assuming
  default locations, so hosts with custom configuration (`PNPM_HOME`, `.npmrc`, `GOPATH`,
  `UV_CACHE_DIR`, ...) get their real caches baked in. macOS hosts now get the pnpm store in
  their specialized images. The tools run from the home directory, so a project's own `.npmrc` or
  `pnpm-workspace.yaml` does not change the result. A tool that is not installed keeps the cache's
  default path.
- Library: `md.WellKnownCaches` is a function that returns a sorted `[]md.WellKnownCache` with the
  name, description, and container paths of each cache, without running any tool. Upgrade: call
  `mounts, err := cache.Resolve(ctx)` on each cache to mount. It runs the host tool that owns the
  cache; on error, the mounts are usable and keep the default location.
- With `ASK_PROVIDER=openaicompatible`, the API key is no longer sent when the `ASK_REMOTE` server
  redirects to another scheme, host or port. Upgrade: if your server redirects this way, set
  `ASK_REMOTE` to the final URL.
