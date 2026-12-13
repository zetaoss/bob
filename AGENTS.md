# bob Repository Guidance

`bob` is a cluster-internal backend shared by `zengine` in dev4, stage3, and prod3. It runs from the `ghcr.io/zetaoss/bob` image in the `zeta-system` namespace on port `8080`.

## Pull Requests and Reviews

- **Direct pushes to `main` are prohibited.** The GitHub ruleset for `main` requires a pull request and a passing `docker-build` check.
- Commit all changes to a working branch and open a pull request with `gh pr create`.
- Before merging, verify both requirements.
  1. The `docker-build` check in the `Pull Request` workflow (`.github/workflows/pull-request.yml`) passes. It runs `go test ./...` and builds the Docker image.
  2. The Codex PR review (`chatgpt-codex-connector`) is complete and all findings are resolved.
- Once both requirements are met, merge with `gh pr merge --squash --delete-branch` and update local `main` with `git checkout main && git pull --ff-only origin main`.

## Local Verification

```sh
make test   # go vet ./... && go test ./...
```

## Release and Deployment

1. After the changes are merged into `main`, create and push a release tag (`v*`) with `git tag vX.Y.Z && git push origin vX.Y.Z`.
2. Wait for `.github/workflows/release.yml` to succeed and publish `ghcr.io/zetaoss/bob:vX.Y.Z`.
3. Update the `pull-images` and `bob` image tags together in `zcluster/zeta-system/bob/deploy.yaml`. Deploy with `make -C zcluster/zeta-system/bob apply`, then verify the rollout and the live endpoints. See `zcluster/docs/bob.md` for details.
