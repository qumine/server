# Reporting a security concern

Use [GitHub private vulnerability reporting](https://github.com/qumine/server/security/advisories/new) (sign in, open the Security tab and select **Report a vulnerability**). Keep the details out of public issues, discussions and pull requests.

## What to include

- The QuMine Server version or commit, your environment and what you expected to happen.
- The impact you saw, especially on worlds, file access, downloads or the agent API.
- A minimal example in a new data directory with synthetic files. Name the server distribution, loader and build, and the agent operation involved.

Remove access tokens, private mod URLs, player identities and world data first. If a credential has already leaked, revoke it with its issuer and tell us what it gave access to, without sending the credential.

## Coordinating a fix

Maintainers can track affected versions, prepare the fix and agree on disclosure in a private advisory. Once it can be disclosed, the changelog names the fixed release and any upgrade steps.
