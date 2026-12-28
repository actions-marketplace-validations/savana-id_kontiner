# Security policy

## Reporting a vulnerability

Report it privately with [**Report a vulnerability**](https://github.com/savana-id/kontiner/security/advisories/new) on GitHub. Do not open a public issue, pull request, or discussion.

Please include the version (`kt version`), what an attacker needs and gains, the steps to reproduce it, and a fix if you know one.

The contacts are the maintainers in [MAINTAINERS.md](MAINTAINERS.md). There is no bug bounty.

## What happens next

These are targets of a small project, not guarantees:

1. **Within 7 days:** we confirm that we received the report.
2. **Within 14 days:** we reproduce it, find the affected versions and components, and rate its severity by impact, the access it needs, and whether an exploit is known.
3. **Within 90 days:** we release a fix and publish a GitHub security advisory, with a CVE if one applies. Problems that are being exploited come first.

We agree on the publication date with the reporter, and credit them unless they prefer otherwise.

An advisory states the affected and fixed versions, severity, impact, workarounds, and timeline.

## Embargo

Until the advisory is published, its details are shared only with the reporter, the maintainers, and people needed for the fix. They may use them to prepare and test the fix, and may not publish them or pass them on. Report a leak in the same private advisory. We then publish as soon as possible, and whoever leaked it may be left out of future embargoes.

## Supported versions

Only the [latest release](https://github.com/savana-id/kontiner/releases/latest) gets security fixes.

## Security considerations

- Boxes isolate the networks of applications from each other. All containers on a node share its kernel, so **do not run code of tenants who do not trust each other on the same node.**
- The operator identity controls the whole cluster. Give CI a deployer identity limited to its Boxes.
- Release files have checksums and signed build provenance. Verify a binary with `gh attestation verify FILE --repo savana-id/kontiner`.
