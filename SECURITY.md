# Security Policy

## Supported versions

Sinuelo is pre-1.0. Only the latest release and `main` receive security fixes.

## Reporting a vulnerability

Please **do not** report security issues in public GitHub issues, discussions or pull requests.

Report them privately through GitHub's [private vulnerability reporting](https://github.com/ErnandesCavalheiro/sinuelo/security/advisories/new). Include:

- what the issue is and its impact (for example, crossing tenant boundaries, API key exposure, or bypassing an approval);
- steps to reproduce, or a proof of concept;
- the affected version or commit.

You can expect an acknowledgement within 3 business days and an initial assessment within 7. Once a fix is released we will publish an advisory and credit you, unless you prefer to stay anonymous.

## Scope

Issues in the Go runtime, the HTTP API, the web UI and the Python and TypeScript SDKs are in scope. The local development setup (`sinuelo dev`, `docker-compose.yml` with default credentials) is not meant for production and is out of scope.
