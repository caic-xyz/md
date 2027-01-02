# Pending md release notes

## Fixes

- `md pull` and `md push` no longer lock the index of a submodule while they look for changes in the repository that
  contains it. A commit that an agent made in the submodule at that moment could fail with `index.lock: File exists`.
