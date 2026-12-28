# Security policy

## Report a vulnerability

Use [GitHub private vulnerability reporting](https://github.com/JoelShajan/winKube/security/advisories/new). Include the winKube version, Windows version and runtime. Describe the expected behavior and the effect you observed. If possible, include a small example that uses test data.

Keep security reports out of public issues and pull requests. Remove credentials, private image names and personal paths from attachments. Never share a kubeconfig, a lab directory or an unedited log. If the private form is unavailable, open an issue asking for a private contact channel without including the details.

## Release scope

The current 0.9.x candidate is for local development under one Windows account. Recheck a problem on the newest preview before filing a report when it is safe to do so. Older previews remain available for reference.

Use a trusted local runtime and images you control. Anyone with access to the administrator kubeconfig can control the lab. Protect the state directory and its backups. Local nodes share the host and runtime. Do not use this setup to isolate untrusted users.

Read [Lab security](docs/security.md) and [the candidate test report](docs/candidate.md) before running workloads. The binaries are unsigned. Compare each download with its entry in the release's `SHA256SUMS` file.
