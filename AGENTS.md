# bob Repository Guidance

`bob`은 `zengine`(dev4·stage3·prod3)이 공용으로 쓰는 클러스터 내부 백엔드(`ghcr.io/zetaoss/bob`, 네임스페이스 `zeta-system`, port `8080`)입니다.

## PR·리뷰 규칙

- **`main` 브랜치에 직접 push하지 않습니다.** GitHub `main` ruleset으로 PR 및 `docker-build` 체크 통과가 강제됩니다.
- 모든 변경은 작업 브랜치에서 커밋한 뒤 `gh pr create`로 PR을 올립니다.
- PR 머지 전 아래 두 가지를 반드시 확인합니다:
  1. `Pull Request` 워크플로(`.github/workflows/pull-request.yml`, `docker-build`: `go test ./...` + Docker 이미지 빌드) 통과
  2. Codex PR 리뷰(`chatgpt-codex-connector`) 완료 및 지적 사항 해소
- 확인이 끝나면 `gh pr merge --squash --delete-branch`로 병합하고, 로컬 `main`을 `git checkout main && git pull --ff-only origin main`으로 맞춥니다.

## 로컬 검증

```sh
make test   # go vet ./... && go test ./...
```

## 릴리스 및 배포

1. 변경이 `main`에 머지된 뒤 릴리스 태그(`v*`)를 생성해 push합니다(`git tag vX.Y.Z && git push origin vX.Y.Z`).
2. `.github/workflows/release.yml`이 성공해 `ghcr.io/zetaoss/bob:vX.Y.Z` 이미지가 게시될 때까지 기다립니다.
3. `zcluster/zeta-system/bob/deploy.yaml`의 `pull-images`와 `bob` 이미지 태그를 함께 올리고, `make -C zcluster/zeta-system/bob apply`로 배포한 뒤 롤아웃 및 실제 엔드포인트 동작을 확인합니다(세부 절차는 `zcluster/docs/bob.md` 참고).
