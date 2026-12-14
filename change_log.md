# Change log

## Unreleased

- Add offline policy-boundary tests: synthetic interactions drive the real Discord handler with no Discord gateway connection and no real credentials (a session object with a synthetic token is created but never opened; callback HTTP is handled in process). `TestDocumentedPolicyBoundary` covers behavior README.md or docs/index.html states; `TestCodeDerivedPolicyBoundary` covers access rules read only from the code (docs/index.html lists command purposes, not who may run them): /howl status, policy and history open to any member, /repo status roles, administrator-only release submission, and configured role ID versus role name mapping. Administrator submission of a release is code-derived fixture setup.
- Boundary tests assert that nothing executes unless allowed: every held, refused or failed step has no `**Action executed:**` reply and no Discord request other than one POST of type 4 (channel message with source) to the synthetic interaction's own callback URL, including callbacks with an unreadable or undecodable body. The synthetic DENY stub names a `send_message` action so dispatching without checking the decision fails. `TestHandoffArgvCarriesTrustedIdentityOnly` asserts the exact evaluator call count (one, or zero when the adapter refuses first, counting empty-argv calls) and that conflicting user-supplied options cannot change the identity or approved flag in its argv; one approval row stores a distinguishable command so a hard-coded release would fail.
- Boundary tests cover the approval lifecycle: retries must reuse the id issued by the hold (a refusal that issues a new id fails); after a failed, malformed or denied evaluation the stored request keeps its requester, command and creation time, the original requester is still refused, a different administrator's retry runs the action once, and replaying the id is refused. With two pending requests, approving one leaves the other stored intact, and an approval whose reply fails to send (HTTP 500) stays consumed. Expiry uses a controlled clock (valid at 23h59m, refused at 24h+1m in the documented test and at exactly 24h in the code-derived test); a failed attempt near 24h does not extend it. The restart case builds a new bot through `NewBot`.
- The tests skip when `howlframe` is not on PATH; set `HOWLBOT_REQUIRE_HOWLFRAME=1` to fail instead of skip. This repository's hosted CI currently runs only the placement check, so it does not run these tests; run `go test ./...` locally.

- Add the canonical HowlProject marker and a hosted placement check.


## Mission007 remediation

F8: authorize before pending reservation; commit only after policy ALLOW; cancellation preserves retries on denial/evaluator failure; concurrent handler history is protected. Added original-failure regression and race-tested handler coverage.
