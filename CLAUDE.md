# CLAUDE.md

@AGENTS.md

<!-- Repo verify command for gstack /build-check and /gstack-ship (pregate
     detects no Go test runner; the suite is fast enough to run whole). -->
gstack:verify: go vet ./... && go test -race -count=1 ./...
