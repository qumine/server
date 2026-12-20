# Reporting a security concern

Use [GitHub private vulnerability reporting](https://github.com/qumine/server/security/advisories/new). Sign in and select **Report a vulnerability** on the Security tab. Keep reports and sensitive details out of public issues, discussions and pull requests.

## What to include

- The affected QuMine Server version or commit, the environment and what you expected.
- The observed impact, especially on world integrity, file access, downloads and the agent API.
- A minimal example using synthetic data. Use a new data directory and synthetic files. Include the server distribution, loader, build and the affected agent operation.

Remove access tokens, private mod URLs, player identities and world data before sharing. If a credential has already been disclosed, revoke it through its issuer and tell the maintainer what was affected without sending the credential.

## Coordinating a fix

Maintainers can use a private advisory to track the affected versions, coordinate a fix and agree on disclosure. Reference the fixed release and any upgrade steps in the changelog once disclosure is appropriate.
