# Change log

## Unreleased

- Add offline policy-boundary tests: synthetic interactions drive the real Discord handler with no Discord gateway connection and no real credentials (a session object with a synthetic token is created but never opened; callback HTTP is handled in process). `TestDocumentedPolicyBoundary` covers behavior README.md or docs/index.html states; `TestCodeDerivedPolicyBoundary` covers access rules read only from the code (docs/index.html lists command purposes, not who may run them): /howl status, policy and history open to any member, /repo status roles, administrator-only release submission, and configured role ID versus role name mapping. `TestHandoffArgvCarriesTrustedIdentityOnly` asserts the exact evaluator call count (one, or zero when the adapter refuses first) and that conflicting user-supplied options cannot change the identity or approved flag in its argv. Every held, refused or failed step also asserts that no action was executed (no `**Action executed:**` reply and no Discord request other than a POST to the synthetic interaction's own callback URL; the handler has no other action executor), and the synthetic DENY stub names a `send_message` action so dispatching without checking the decision fails, retries must reuse the id issued by the hold (a refusal that issues a new id fails), and one approval row stores a distinguishable command so a hard-coded release would fail. Administrator submission of a release is code-derived fixture setup. Expiry uses a controlled clock (valid at 23h59m, refused at 24h+1m in the documented test and at exactly 24h in the code-derived test); the restart case builds a new bot through `NewBot`. The tests skip when `howlframe` is not on PATH; set `HOWLBOT_REQUIRE_HOWLFRAME=1` to fail instead of skip. This repository's hosted CI currently runs only the placement check, so it does not run these tests; run `go test ./...` locally.

- Add the canonical HowlProject marker and a hosted placement check.


## Mission007 remediation

F8: authorize before pending reservation; commit only after policy ALLOW; cancellation preserves retries on denial/evaluator failure; concurrent handler history is protected. Added original-failure regression and race-tested handler coverage.
