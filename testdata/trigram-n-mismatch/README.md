# Trigram N mismatch goldens (#147)

Both files were written by ami-gin v1.6.0 with go1.26.9. Each has four row
groups, one document per row group, and the string paths `$.s` and `$.t`.

| File | Content |
|------|---------|
| `legacy-n3to4.gin` | Damaged: `N` of the `$.s` trigram index was changed from 3 to 4 after `Add`, so the file holds 3-character grams and an `N` of 4 |
| `legacy-padded.gin` | Healthy: the `$.s` trigram index has the padding `$` and an `N` of 3 |

## Regenerate

`Encode` refuses the damaged index since #146, so use a worktree of v1.6.0. Run
this from the repository root:

```sh
(
  set -eu
  out="$PWD/testdata/trigram-n-mismatch"
  tmp="$(mktemp -d)"
  trap 'git worktree remove --force "$tmp/tree"; rmdir "$tmp"' EXIT
  git worktree add --detach "$tmp/tree" v1.6.0
  mkdir "$tmp/tree/cmd/gen"
  cp "$out/gen/main.go" "$tmp/tree/cmd/gen/"
  cd "$tmp/tree"
  GOTOOLCHAIN=go1.26.9 go run ./cmd/gen "$out"
  cd "$out"
)
```
