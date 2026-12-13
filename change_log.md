# Change log

## Unreleased

- Add offline policy-boundary tests: synthetic interactions drive the real Discord handler with no Discord gateway connection and no real credentials (a session object with a synthetic token is created but never opened; callback HTTP is handled in process). `TestDocumentedPolicyBoundary` covers behavior README.md or docs/index.html states; `TestCodeDerivedPolicyBoundary` covers access rules read only from the code (docs/index.html lists command purposes, not who may run them): /howl status, policy and history open to any member, /repo status roles, administrator-only release submission, and configured role ID versus role name mapping. `TestHandoffArgvCarriesTrustedIdentityOnly` asserts exactly one evaluator call per interaction and that conflicting user-supplied options cannot change the identity or approved flag in its argv. Expiry uses a controlled clock (valid at 23h59m, refused at exactly 24h). The tests skip when `howlframe` is not on PATH; set `HOWLBOT_REQUIRE_HOWLFRAME=1` to fail instead of skip.

- Add the canonical HowlProject marker and a hosted placement check.


## Mission007 remediation

F8: authorize before pending reservation; commit only after policy ALLOW; cancellation preserves retries on denial/evaluator failure; concurrent handler history is protected. Added original-failure regression and race-tested handler coverage.
