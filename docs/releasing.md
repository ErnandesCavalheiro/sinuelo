# Releasing

Three artifacts are released separately, each by pushing a tag:

| Artifact | Tag | Workflow | Goes to |
|---|---|---|---|
| Runtime | `vX.Y.Z` | `release.yml` | GitHub release (binaries), `ghcr.io` (image), Go module |
| TypeScript SDK | `sdk-typescript-vX.Y.Z` | `release-typescript-sdk.yml` | npm |
| Python SDK | `sdk-python-vX.Y.Z` | `release-python-sdk.yml` | PyPI |

Before any of them: the commit is merged to `main`, CI on it is green, and [CHANGELOG.md](../CHANGELOG.md) has its entry (rename `Unreleased`, or move the released lines to a new heading with the date).

Published versions cannot be replaced: npm and PyPI refuse to reuse a version number, and the Go module proxy caches a tag forever. To fix a bad release, publish the next patch.

## Runtime

1. Optionally check the build locally: `scripts/release-binaries.sh X.Y.Z` writes the archives and checksums to `dist/`.
2. Tag the merged commit and push the tag:

   ```sh
   git switch main && git pull
   git tag -a vX.Y.Z -m "Sinuelo X.Y.Z"
   git push origin vX.Y.Z
   ```

3. The workflow tests the commit, creates the GitHub release with six archives and `checksums.txt`, and pushes the image for `linux/amd64` and `linux/arm64` as `X.Y.Z` and `latest`. A tag with a suffix such as `-rc.1` creates a pre-release and leaves `latest` alone. Every other tag moves `latest`, including a patch for an older line.
4. Check: `docker run --rm ghcr.io/ernandescavalheiro/sinuelo:X.Y.Z version`, then follow the [quickstart](../README.md#quickstart) in an empty folder.

**First release only:**

- Make the image public: GitHub → your profile → Packages → `sinuelo` → Package settings → Change visibility → Public. New packages are private, and the quickstart cannot pull a private one.
- Release the Python SDK too (below), and remove the "Available from the first release" notes from the README.

## TypeScript SDK (npm)

`sinuelo@0.1.0` is already published, so the next tag is a new version.

**One-time setup:** on npmjs.com, open the `sinuelo` package → Settings → Trusted publisher → GitHub Actions, with owner `ErnandesCavalheiro`, repository `sinuelo`, workflow `release-typescript-sdk.yml` and no environment. Leave direct `npm publish` off: the workflow only stages a version, and you approve it. A new configuration expires if nothing is published with it within 2 days; if that happens, delete it and add it again.

Each release:

1. In `sdk/typescript`, run `npm version X.Y.Z --no-git-tag-version` (updates `package.json` and `package-lock.json`). Merge the change.
2. `git tag -a sdk-typescript-vX.Y.Z -m "TypeScript SDK X.Y.Z" && git push origin sdk-typescript-vX.Y.Z`
3. The workflow checks the tag against the version, tests, builds and stages the package with provenance. It is not public yet.
4. On npmjs.com, open **Staged Packages** in your account, check the version and click **Approve** (asks for two-factor authentication).

## Python SDK (PyPI)

**One-time setup, before the first tag:**

1. On [pypi.org](https://pypi.org), create an account and turn on two-factor authentication.
2. Under Your account → Publishing → Add a new pending publisher (GitHub), enter: project name `sinuelo`, owner `ErnandesCavalheiro`, repository `sinuelo`, workflow `release-python-sdk.yml`, environment `pypi`. A pending publisher does not reserve the name; the first release does.
3. In the GitHub repository → Settings → Environments, create `pypi`. Add yourself as a required reviewer to approve each publish, and limit its deployment tags to `sdk-python-v*`.

Each release:

1. Set `version` in `sdk/python/pyproject.toml` and merge it. (0.1.0 is not published yet, so the first release needs no bump.)
2. `git tag -a sdk-python-vX.Y.Z -m "Python SDK X.Y.Z" && git push origin sdk-python-vX.Y.Z`
3. The workflow checks the tag against the version, tests, builds the wheel and sdist, imports each from a clean environment and publishes them.
