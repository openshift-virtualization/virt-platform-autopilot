# Contributing to virt-platform-autopilot

Thank you for your interest in contributing to the virt-platform-autopilot project!

## Getting Started

The virt-platform-autopilot is a template-driven platform operator that manages OpenShift Virtualization infrastructure automatically. Most contributions involve adding new managed resources (assets) or improving existing ones.

## How to Contribute

### Adding New Platform Components

The most common contribution is adding new assets to extend the platform's capabilities. See the **[Adding Assets Guide](docs/adding-assets.md)** for step-by-step instructions on:

- Creating template files
- Adding entries to the metadata catalog
- Testing your assets
- Handling soft dependencies
- Generating RBAC permissions

### Development Workflow

1. **Fork the repository** and create a feature branch
2. **Make your changes** following the patterns in the codebase
3. **Test your changes**:
   ```bash
   make test              # Run unit tests
   make test-integration  # Run integration tests
   make kind-setup        # Setup local cluster
   make deploy-local      # Deploy and test locally
   ```
4. **Format your code**: `make fmt`
5. **Submit a pull request** with a clear description of your changes

### Local Development

For setting up a local development environment with Kind (Kubernetes in Docker), see the **[Local Development Guide](docs/local-development.md)**.

Quick start:
```bash
make kind-setup        # Setup local cluster with CRDs
make deploy-local      # Deploy autopilot
make logs-local        # View logs
make redeploy-local    # Redeploy after changes
```

## Code Guidelines

### Go Code

- Follow standard Go formatting (`gofmt`, `goimports`)
- Add unit tests for new functionality
- Keep functions focused and well-named
- Document exported functions and types

### Templates

- Use `.yaml.tpl` extension for Go templates
- Use `.yaml` for static resources
- Handle missing CRDs gracefully with `crdExists` checks
- Make templates idempotent (same input = same output)
- Add comments for complex template logic

### Documentation

- Update relevant documentation when adding features
- Keep examples current and working
- Use clear, concise language
- Include code examples where helpful

## Project Structure

```
virt-platform-autopilot/
├── cmd/                  # Entrypoints and CLI tools
├── pkg/                  # Core implementation
│   ├── controller/       # Main reconciler
│   ├── engine/           # Rendering and patching
│   ├── assets/           # Asset loading
│   └── overrides/        # User customization logic
├── assets/               # Embedded templates
│   ├── active/           # Applied to cluster
│   └── tombstones/       # Marked for deletion
├── config/               # Kubernetes manifests
└── docs/                 # Documentation
```

## Testing

All contributions should include appropriate tests:

### Unit Tests

```bash
make test
```

Test individual functions and logic. Located in `*_test.go` files alongside source code.

### Integration Tests

```bash
make test-integration
```

Test full controller behavior using envtest (simulated API server).

### Local Cluster Testing

```bash
make kind-setup
make deploy-local
kubectl get pods -n openshift-cnv
```

Test with real Kubernetes cluster (Kind).

## Pull Request Process

1. **Ensure all tests pass** before submitting
2. **Update documentation** if adding features or changing behavior
3. **Keep PRs focused** - one feature or fix per PR
4. **Write clear commit messages** describing what and why
5. **Respond to review feedback** promptly

### Automated Review and PR Labels

Pull requests are reviewed automatically by CodeRabbit, configured in
[`.coderabbit.yaml`](.coderabbit.yaml). The review is advisory: it does not
approve, block, or merge anything, and its findings are suggestions for you and
your human reviewers to weigh. CodeRabbit's own Go, shell, and Python linters
are intentionally disabled there, because the Lint workflow already runs
golangci-lint, `make shellcheck`, and `make lint-python` on every pull request.
Note that `make lint` runs golangci-lint only; run `make shellcheck` and
`make lint-python` separately when you change shell or Python assets.

CodeRabbit applies the labels below. They are classification aids, not gates.

| Label | Meaning |
| --- | --- |
| `high-risk` | Changes an asset in a GA feature, or touches tombstones, MachineConfig assets, MachineConfiguration policy assets, Node Disruption Policy metadata, or non-test code in `pkg/engine`, `pkg/controller`, `pkg/assets`, or `pkg/overrides`. GA assets are installed for all supported customers; the other paths can delete managed resources, reboot nodes, or change SSA and override behavior. |
| `low-risk` | Only documentation, tests, or generated feature-status output. |
| `standard-risk` | Neither of the above, including ordinary non-GA asset changes. A neutral classification, not an unreviewed one. |
| `GA-assets` | Changes an asset belonging to a GA feature. |
| `non-GA-assets` | Changes an asset, but no affected feature is GA. |
| `graduation` | Changes the derived maturity of an existing feature in either direction. Adding or removing a feature is not a graduation. |
| `graduation-to-ga` | Promotes an existing feature from DP or TP to GA. |
| `graduation-from-ga` | Demotes an existing feature from GA to DP or TP. |
| `new-ga-feature` | Introduces a new GA feature; it is not a graduation, but needs release-process review. |
| `missing-jira-ref` | A graduation or new GA feature with no `CNV-<number>` reference in its title, description, or commits. Not applied to bot-authored PRs or PRs labeled `automated`. |
| `release-type-mismatch` | The cited public Jira issue, or its explicit public parent Epic, shows a Release Type that disagrees with the derived feature maturity. Advisory only. |
| `release-type-unverified` | A CNV reference exists, but public Jira access cannot resolve the relevant Epic and its explicit Release Type. Advisory only. |
| `release-type-verified` | The cited public Jira issue, or its explicit public parent Epic, shows a Release Type that matches the derived feature maturity. Advisory only. |

Exactly one risk label and at most one asset-maturity label apply at a time.
Graduating PRs and new GA features must cite their Jira issue, because the
`Release Type` field on the corresponding Epic has to be reconciled with the
new maturity: `Dev Preview` for DP, `Tech Preview` for TP, `GA` for GA.
CodeRabbit uses a cited Epic directly, or follows an explicitly shown public
parent/Epic relationship from a cited child issue. If it cannot resolve that
hierarchy and the field publicly, it applies `release-type-unverified`. These
labels are advisory and do not replace manual release approval. See the Feature
maturity derivation section of [`docs/external-apis.md`](docs/external-apis.md)
for how maturity is derived.

When one PR requires several public Release Type comparisons, CodeRabbit uses
one outcome: any mismatch wins; otherwise any unresolved comparison is
`release-type-unverified`; `release-type-verified` requires every comparison to
match.

Automatic review is skipped only for pull requests labeled `do-not-merge/work-in-progress` or `crds` (the CRD sync, which only refreshes the pinned CRD collection under `test/crds/`). Automation alone never suppresses review: automated PRs such as the audit dashboard sync are reviewed like any other change, including the merge-risk evaluation behind the `low-risk`/`standard-risk`/`high-risk` labels.

Add `do-not-merge/work-in-progress` to skip automatic review while iterating.

### Contributor compliance with Developer Certificate of Origin (DCO)

We require every contributor to certify that they are legally permitted to
contribute to this project. A contributor expresses this by signing their
commits, thereby stating compliance with the
[Developer Certificate of Origin](https://developercertificate.org/).

A signed commit includes a line like the following in the commit message:

```
Signed-off-by: Jane Doe <jane.doe@example.com>
```

Add `--signoff` to your git commit command, or use `git commit -s`. See
[Commit Messages](#commit-messages) below for message formatting.

### Commit Messages

Follow these guidelines:
- Use imperative mood ("Add feature" not "Added feature")
- Keep first line under 72 characters
- Include details in body if needed
- Reference issues: "Fixes #123"

Example:
```
Add GPU passthrough asset for NVIDIA devices

Implements automatic GPU passthrough configuration when NVIDIA
devices are detected. Uses soft dependencies to gracefully handle
clusters without GPU operator installed.

Fixes #42
```

## Getting Help

- **Documentation**: Start with [README.md](README.md) and [docs/](docs/)
- **Issues**: Check existing issues or open a new one
- **Architecture**: See [ARCHITECTURE.md](docs/ARCHITECTURE.md) for technical details

## Code of Conduct

Be respectful, inclusive, and collaborative. We welcome contributors of all backgrounds and skill levels.

## License

By contributing, you agree that your contributions will be licensed under the
Apache License, Version 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

---

**Ready to add your first asset?** Start with the **[Adding Assets Guide](docs/adding-assets.md)**!
