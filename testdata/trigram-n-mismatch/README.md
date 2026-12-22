# Trigram N mismatch goldens (#147)

Both files were written by ami-gin v1.6.0 with go1.26.9. Each has four row
groups, one document per row group, and the paths `$.s` and `$.t`.

| File | Content |
|------|---------|
| `legacy-n3to4.gin` | Damaged: `N` of the `$.s` trigram index was changed from 3 to 4 after `Add`, so the file holds 3-character grams and an `N` of 4 |
| `legacy-padded.gin` | Healthy: the `$.s` trigram index has the padding `$` and an `N` of 3 |

## Regenerate

`Encode` refuses the damaged index since #146, so use a worktree of v1.6.0:

```sh
tree="$(mktemp -d)/v1.6.0"
git worktree add --detach "$tree" v1.6.0
mkdir "$tree/cmd/gen"
cp testdata/trigram-n-mismatch/gen/main.go "$tree/cmd/gen/"
out="$PWD/testdata/trigram-n-mismatch"
(cd "$tree" && GOTOOLCHAIN=go1.26.9 go run ./cmd/gen "$out")
git worktree remove --force "$tree"
```
