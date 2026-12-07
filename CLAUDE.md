# ai-control-plane: how work is done here

The relay meters every AI call for several products (Hubbly, RealLife, the monorepo…), so a bug here is a wrong bill
everywhere at once. The quality bar follows the Hubbly factory's method (`~/yodsoft/workspace/fabrica`, adopted here
on 2026-12-07 at Rodrigo's request), trimmed to a Go-only repo.

## Every change
- **A test that fails first, for the reason you expect**, then the smallest change that passes it. The test calls the
  code the way its user does (HTTP for handlers, a real Postgres for SQL) and checks what that user would see. A test
  that would still pass if every function returned nothing is thrown away.
- Database code is tested against a real database: `TEST_DB_URL` (CI: Postgres 16). Anything that also runs on
  CockroachDB is run once against it by hand before a release (`docker run cockroachdb/cockroach start-single-node`).
- Comments say why, never what. Existing rationale stays.
- Nothing extra: a feature not asked for, not required by the contract, and not decided in writing does not go in.
- Never Python. Go or bash.

## Before asking for review
Run on the files the change touched, and only count findings on lines the change created or modified
(`git diff -U0 <base>`):
- **Mutation:** `mutate4go <file.go> --test-command 'go test -count=1 ./<pkg>/' --timeout-factor 60`. Each survivor
  gets a test, or the dead code goes, or one line says why it is equivalent. Report kills by test, compile and timeout
  separately (a timeout "kill" proves nothing). Delete the `// mutate4go-manifest` block and `target/` before committing.
- **CRAP:** `crap4go <pkg dir> --test-command 'go test -count=1 -coverpkg=./<pkg> ./<pkg> {coverprofile}'`, one package
  per call. A new or changed function at CRAP 10 or more gets tests, a split, or a line saying why it stays.
- **DRY:** `dry4go --json --min-nodes 30 <changed files> | go run ~/yodsoft/workspace/fabrica/ferramentas/dry-filtro/main.go --base <base>`.
  Each group: merge it, or "same shape, different meaning".
- Cleanup has a ceiling of about 30 steps; what does not fit is listed, never a new round.

The machine is shared with the factory: everything that builds or tests goes through
`~/yodsoft/workspace/fabrica/bin/vez <command>`, one at a time by day. Mutation is low priority there and may wait.

## Review
- Reviewed by an agent that did not write the change. It gets the code and the sources (this file, the contract in
  `docs/metering-contract.md`, the request), never the author's conclusion.
- A doubt that could invert the change is checked with a probe before the verdict.
- One full pass and one short pass over the fixes. What is left goes to Rodrigo as a decision, not another round.

## Screens (the console, `internal/console`)
- After the screens work, a second pass only on presentation (hierarchy, density, empty and error states, phone, dark
  and light) before Rodrigo sees them.
- Rodrigo approves screens from a page of real captures (desktop and phone, dark and light), never from file paths.
  Headless Chrome will not lay out below 485 px; capture phones at that width and say so.
- The console is read-only and operator-only: tenants are internal service accounts and never see it.

## Releases
- Semver tags `vX.Y.Z` publish `ghcr.io/rwrz/ai-control-plane` (public). A migration in a release is called out to every
  consumer, with the version `server migrate up` must reach.
- Commit and push by path (`git commit -- <files>`); a feature branch and a PR into `main`.
