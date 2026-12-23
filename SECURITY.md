# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem. Report it privately through GitHub:
**Security → Report a vulnerability** on
[github.com/aivandrago/skt-operator](https://github.com/aivandrago/skt-operator/security/advisories/new)
(private vulnerability reporting), or by e-mail to **security@hypersurgery.dev**.

Include what the operator did, what an attacker could reach, and how to reproduce it. We aim to
acknowledge within three working days and to agree a disclosure date with you once the fix is
understood; credit is yours unless you ask otherwise.

## Supported versions

Fixes go into the latest release; older releases get no fixes: upgrade.

## Automated checks

Every change is checked by CodeQL, gitleaks (secrets), dependency review on pull requests and
Dependabot; GitHub secret scanning with push protection is on.
