# Changelog

fleet-install is new software. Releases are tagged `0.x`; there are no compatibility guarantees before 1.0.

## Unreleased

- `files:` per target in `fleet-deploy/v1`: declared files or directories from the tarball (an app's `runner/`, say) are installed into the release dir beside the binary with their tarball modes (group/other write masked). Paths are local, symlinks and special files are refused, a missing path fails the deploy before anything is installed, the identical-binary shortcut now also compares the declared files, rollback relinks a release together with its files, and `--dry-run` lists them.
- Concurrent runs no longer collide in the shared download cache: each download goes into its own temp dir, is verified against `SHA256SUMS`, and is renamed into `cache/<app>/run-<id>` atomically (an existing complete dir is verified and reused).
- Extraction keeps each file's permission bits (group/other write masked) instead of normalizing them to 0644/0755.
- Use filepath.IsLocal on archive header names before path cleaning/joining, retaining traversal/link rejection and making the extraction boundary explicit to CodeQL.

## v0.0.1 - 2026-10-25

First tagged release. Installs a CI-built release described by a `deploy.yaml` shipped in the release tarball: download and verify (sha256), extract, back up databases, switch the `current` symlink, restart and health-check, with rollback to the previous release.
