# Pending md release notes

- `md stop`, the stop before `md fork`, and runtime shutdown return immediately instead of waiting 10 seconds for the
  runtime to kill the container. Containers created by an earlier md keep the old entrypoint and still wait; recreate
  them to get the fix.
