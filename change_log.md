# Change log

## Unreleased

- Add offline policy-boundary tests: synthetic interactions drive the real Discord handler (no session, no token, no network) and assert the documented allow and refusal behavior.

- Add the canonical HowlProject marker and a hosted placement check.


## Mission007 remediation

F8: authorize before pending reservation; commit only after policy ALLOW; cancellation preserves retries on denial/evaluator failure; concurrent handler history is protected. Added original-failure regression and race-tested handler coverage.
