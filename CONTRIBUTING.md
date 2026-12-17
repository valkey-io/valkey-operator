# Contributing to Valkey Operator

Thank you for your interest in contributing to the Valkey Operator! We welcome contributions from the community.

## Getting Started

### Prerequisites

- Go 1.24.0+
- Docker 17.03+
- kubectl v1.11.3+
- Access to a Kubernetes cluster (kind, minikube, or cloud provider)

### Development Tools

This project uses the following tools during development.

#### golangci-lint

To install `golangci-lint` locally follow the [official documentation](https://golangci-lint.run/usage/install/#local-installation).

#### pre-commit

To install `pre-commit` locally follow the [official documentation](https://pre-commit.com/#install).
`pre-commit` uses the [.pre-commit-config.yaml](.pre-commit-config.yaml) configuration file located in the root of the
project.

To set up the `git` hook script execute the following command so that the pre-commit steps runs automatically on
each commit.
```bash
pre-commit install
```

### Development Setup

See the [Developer Guide](./docs/developer-guide.md) for detailed setup instructions.

#### Optional: kubebuilder
[Kubebuilder](https://kubebuilder.io/) is the framework we use for the operator. You will normally not need to use the kubebuilder CLI directly unless you are adding new CRDs or making major changes to the project structure.

Quick start:

```bash
# Clone the repository
git clone https://github.com/valkey-io/valkey-operator.git
cd valkey-operator

# Install dependencies
make generate
make manifests

# Run tests
make test

# Run the operator locally
make install
make run
```

## How to Contribute

### Reporting Bugs

Found a bug? Please [open an issue](https://github.com/valkey-io/valkey-operator/issues/new).

### Suggesting Features

Have an idea? Start a discussion in [GitHub Discussions](https://github.com/valkey-io/valkey-operator/discussions) under the "Ideas" category. This helps gather community feedback before opening an issue or PR.

### Submitting Pull Requests

1. **Fork the repository** and create a branch from `main`. Never push directly to `valkey-io/valkey-operator`.
2. **Make your changes** following our coding standards (below)
3. **Add tests** for new functionality
4. **Run tests and linting**: `make test lint`
5. **Update documentation** if needed
6. **Commit with clear messages** describing what and why
7. **Open a Pull Request** using the [PR template](.github/pull_request_template.md), which requires a linked issue, summary, implementation details, limitations, testing notes, and a completed checklist

Stack PRs for larger changes — break work into a sequence of focused, reviewable PRs rather than one large change. For example: add new primitives in one PR, then wire them into existing controllers in a follow-up.

#### Optional: pre-PR review with an agent

If you use an AI coding agent, the repo ships a `pre-pr-review` skill at [`.agents/skills/pre-pr-review/`](.agents/skills/pre-pr-review/SKILL.md). It runs `make lint test`, reviews your diff, deploys your branch to a fresh kind cluster, and exercises the changed behaviour. It writes a report to `.review/`, named after your branch, and prints a block to paste into the PR's Testing section.

You need Docker, [kind](https://kind.sigs.k8s.io/), and the Go toolchain from the [Developer Guide](./docs/developer-guide.md). [`gh`](https://cli.github.com/) is optional; the skill uses it to read linked issues. The kind cluster stays up afterwards, and the skill prints the command to delete it.

In your coding agent, run `/pre-pr-review` or ask it to run the `pre-pr-review` skill. If your agent doesn't find the skill, symlink the skill directory into the agent's skills directory, or ask the agent to read and follow `.agents/skills/pre-pr-review/SKILL.md`. The check is optional, and CI runs the e2e suite on every PR either way. PRs that have been through it, with its recommendations acted on, get reviewed faster.

We'll review your PR as soon as possible. Be patient and responsive to feedback.

## Developer Certificate of Origin (DCO)

This project requires all contributors to sign off on their commits, certifying that you have the right to submit the code under the project's license.

By signing off, you agree to the [Developer Certificate of Origin (DCO)](https://developercertificate.org/):

```
Developer Certificate of Origin
Version 1.1

Copyright (C) 2004, 2006 The Linux Foundation and its contributors.

Everyone is permitted to copy and distribute verbatim copies of this
license document, but changing it is not allowed.


Developer's Certificate of Origin 1.1

By making a contribution to this project, I certify that:

(a) The contribution was created in whole or in part by me and I
    have the right to submit it under the open source license
    indicated in the file; or

(b) The contribution is based upon previous work that, to the best
    of my knowledge, is covered under an appropriate open source
    license and I have the right under that license to submit that
    work with modifications, whether created in whole or in part
    by me, under the same open source license (unless I am
    permitted to submit under a different license), as indicated
    in the file; or

(c) The contribution was provided directly to me by some other
    person who certified (a), (b) or (c) and I have not modified
    it.

(d) I understand and agree that this project and the contribution
    are public and that a record of the contribution (including all
    personal information I submit with it, including my sign-off) is
    maintained indefinitely and may be redistributed consistent with
    this project or the open source license(s) involved.
```

### How to Sign Off

Add a `Signed-off-by` line to your commit messages:

```bash
git commit -s -m "Add new feature"
```

The `-s` flag automatically adds the sign-off line with your name and email:

```
Add new feature

Signed-off-by: Your Name <your.email@example.com>
```

### Signing Off Previous Commits

If you forgot to sign off your commits, you can amend them:

```bash
# For the last commit
git commit --amend --signoff

# For multiple commits (interactive rebase)
git rebase -i HEAD~N  # where N is the number of commits
# Mark commits as 'edit', then for each:
git commit --amend --signoff
git rebase --continue
```

**Important:** All commits in a PR must be signed off. PRs without sign-offs will not be merged.

## Coding Standards

- Follow standard Go conventions and idiomatic Go code
- Keep changes minimal; match the style of surrounding code rather than introducing new patterns
- Avoid unrelated refactors in the same PR
- Run `go fmt` before committing (or use `make fmt`)
- Start new Go files with the header in `hack/boilerplate.go.txt`, using the current year. CI rejects new files with any other year
- Add comments for exported functions and types
- Write unit tests for new code
- Edit a ValkeyCluster field or CEL rule on the `v1alpha1` spec or status type. Edit a marker on the ValkeyCluster root in both `api/v1alpha1` and `api/v1beta1`. Leave ValkeyNode in `api/v1alpha1`. Then run `make manifests generate`

## Project Structure

```
valkey-operator/
├── api/v1alpha1/          # ValkeyNode, and the ValkeyCluster spec and status types
├── api/v1beta1/           # ValkeyCluster root type (storage version)
├── cmd/                   # Main application entry point
├── config/                # Kubernetes manifests and Kustomize configs
├── internal/controller/   # Controller reconciliation logic
├── docs/                  # Documentation
└── test/                  # E2E and integration tests
```

## Testing

```bash
# Run unit tests
make test

# Run specific tests
go test ./internal/controller/... -v
```

### E2E
End-to-end tests are executed against pull requests and are required to pass in order for the PR to be mergeable.

To run end-to-end tests locally, you can execute the below command.
```bash
# Run E2E tests (requires cluster)
make test-e2e
```

To run specific e2e tests locally use the `Focus` decorator of the Ginkgo library (see [docs](https://onsi.github.io/ginkgo/#focused-specs)). <br/>
Select a test case e.g.
```go
It("creates a cluster with custom users", func() {...}
```
Add the `Focus` decorator
```go
It("creates a cluster with custom users", Focus, func() {...}
```
Run `make test-e2e`. It'll just run the selected test case.


## Making Changes to the API

If you need to modify the ValkeyCluster CRD:

1. Edit the field on the `v1alpha1` spec or status type. Edit a root marker on both root types
2. Add kubebuilder markers for validation and defaults
3. Regenerate manifests: `make manifests generate`
4. Update the sample CR in `config/samples/`
5. Test with `make install` to apply the updated CRD

### Updating RBAC permissions

If you add or modify `//+kubebuilder:rbac` markers in any controller file, `make manifests` will regenerate `config/rbac/role.yaml`. You must **also manually apply the same changes** to the Helm chart ClusterRole at [`valkey-operator/templates/clusterrole.yaml`](https://github.com/valkey-io/valkey-helm/blob/main/valkey-operator/templates/clusterrole.yaml) in the [valkey-helm](https://github.com/valkey-io/valkey-helm) repository. Failing to do so means Helm-installed deployments will be missing the new permissions.

## Development Workflow

```bash
# 1. Make code changes
vim internal/controller/valkeycluster_controller.go

# 2. Update generated code and manifests
make manifests generate

# 3. Run tests
make test

# 4. Test locally
make install    # Install CRDs
make run        # Run controller locally

# 5. Build and test container
make docker-build IMG=valkey-operator:dev
make deploy IMG=valkey-operator:dev DEPLOY_DIR=config/dev
```

## Code Review Process

- All submissions require review from maintainers
- We may ask for changes or improvements
- Once approved, a maintainer will merge your PR
- PRs should pass all CI checks before merging

## Release Branches

From 1.0, each minor release has a branch named `release-X.Y`, cut from `main` once the release has a candidate. Its release candidates, its release and its patch releases are tagged from that branch (`v1.0.0-rc2`, `v1.0.0`, `v1.0.1`).

Every change merges to `main` first. To ship a fix in a release, open a second PR against `release-X.Y` that cherry-picks the merged commit with `git cherry-pick -x <sha>` and links the original PR. Release branches take fixes only; features wait for the next minor release.

A push to `release-X.Y` publishes the image `ghcr.io/valkey-io/valkey-operator:release-X.Y`. The `latest` image tag follows the highest stable release.

## Questions?

- 💬 Ask in [GitHub Discussions](https://github.com/valkey-io/valkey-operator/discussions)
- 📖 Check the [Developer Guide](./docs/developer-guide.md)
- 📝 Read the [Support Guide](./SUPPORT.md)

## Code of Conduct

Be respectful, inclusive, and constructive. We're all here to build something great together.

## License

By contributing, you agree that your contributions will be licensed under the Apache License 2.0.

---

**Thank you for contributing to Valkey Operator!** 🙌
