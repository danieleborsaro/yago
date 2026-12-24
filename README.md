# YAGO (Yet Another GitOps)

[![Coverage](https://github.com/danieleborsaro/yago/actions/workflows/coverage.yml/badge.svg)](https://github.com/danieleborsaro/yago/actions/workflows/coverage.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/danieleborsaro/yago)](https://goreportcard.com/report/github.com/danieleborsaro/yago)
[![codecov](https://codecov.io/gh/danieleborsaro/yago/branch/main/graph/badge.svg)](https://codecov.io/gh/danieleborsaro/yago)

> **Note**: Once coverage badges are configured with a GitHub Gist, the static workflow badge above can be replaced with dynamic coverage percentage badges. See [Coverage Tracking Documentation](docs/COVERAGE_TRACKING.md#coverage-badges) for setup instructions.

A Go implemntation providing tools for handling desired state configuration in the context of a GitOps framework.

## Features

- **YAML Processing**: Load, merge, and validate YAML files with custom lookup functions
- **Schema Validation**: Support for GitOps schema versions 1.0.0 and 2.0.0
- **CLI Interface**: Command-line interface
- **Desiredstate Management**: Validate, assemble, promote, and compare desired state configurations
- **Custom Lookups**: Environment variable and YAML value lookups with `[[...]]` syntax
- **Modular Design**: Clean separation of concerns with utility packages
- **Quality Assurance**: Comprehensive linting with golangci-lint, yamllint, and pre-commit hooks
- **CI/CD Integration**: GitHub Actions workflows for automated testing and quality checks

## Installation

### From Binary Releases

Download the latest binary for your platform from the [releases page](https://github.com/danieleborsaro/yago/releases).

### From Source

```bash
git clone git@github.com-personal:danieleborsaro/yago.git
cd yago
make deps
make build
```

## Releases and GoReleaser

Release artifacts are built and published by GoReleaser from version tags. A tag such as `v0.1.0` becomes the application version and is injected into the binary together with the commit and build date.

The release workflow runs automatically when a tag matching `v*` is pushed:

```bash
git tag v0.1.0
git push origin v0.1.0
```

Each release contains archives for Linux, macOS, and Windows on amd64 and arm64, a SHA-256 checksum file, and a Cosign signature bundle for that checksum file.

### Local GoReleaser commands

GoReleaser is the source of truth for release builds. Make remains available as a local convenience wrapper:

```bash
make release-check     # Validate .goreleaser.yaml
make release-build     # Build release binaries without publishing
make release-snapshot  # Build local archives and checksums without publishing
```

Local snapshot signing requires `cosign` to be installed. GitHub Actions uses keyless Cosign signing through GitHub's OIDC identity and does not require a private signing key.

### Verify a release

Download the checksum file and its `.sigstore.json` bundle from the GitHub release, then verify the signature:

```bash
cosign verify-blob \
  --certificate-identity "https://github.com/danieleborsaro/yago/.github/workflows/release.yml@refs/tags/v0.1.0" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  --bundle yago_checksums.txt.sigstore.json \
  yago_checksums.txt
```

After the signature verifies, validate the downloaded archives:

```bash
sha256sum --check --ignore-missing yago_checksums.txt
```

<!-- ### Using Docker

```bash
docker pull ghcr.io/danieleborsaro/yago:latest
docker run --rm yago:latest --help
``` -->

## Usage

### CLI Commands

```bash
# Show help
yago --help

# List supported schema versions
yago desiredstate printschema --list

# Validate a YAML file
yago desiredstate validate myfile.yaml

# Validate with specific schema version
yago desiredstate validate --schema-version 2.0.0 myfile.yaml

# Assemble multiple YAML files
yago desiredstate assemble file1.yaml file2.yaml --output merged.yaml

# Promote the desired state on one branch into the one on another
yago desiredstate promote -r eu-west-1 -d desiredstate.yaml -D desiredstate.yaml -S dev -T prod

# Compare two configurations
yago desiredstate compare dev.yaml prod.yaml

# Check component versions across environments
yago desiredstate checkversions myfile.yaml

# Lock / unlock a desired state
yago desiredstate lock myfile.yaml
yago desiredstate unlock myfile.yaml

# Show status of a desired state
yago desiredstate status myfile.yaml

# AWS Secrets Manager
yago sm plan -r eu-west-1 -d my-app/secrets/create/desiredstate.yaml
yago sm create -r eu-west-1 -d my-app/secrets/create/desiredstate.yaml
yago sm validate -r eu-west-1 -d my-app/secrets/create/desiredstate.yaml

# Bitbucket pipelines
yago bb pipeline validate -f my-stack/pipeline.yaml
yago bb pipeline assemble -f my-stack/pipeline.yaml -e dev
yago bb pipeline run -f my-stack/pipeline.yaml -e dev
yago bb pipeline trigger --dry-run

# Enable verbose logging
yago --verbose desiredstate validate myfile.yaml
```

### Secrets Manager

`yago sm` (alias `secretsmanager`) creates and checks the secrets described by the `secrets` block of a desired
state's Terraform configuration, keyed by AWS region. Terraform root modules read the same block. It only describes the
secrets; their values are never in it:

```yaml
secrets:
  eu-west-1:
    database:
      is_created_here: true       # this configuration creates the secret; false means it must already exist
      name: my-app/database       # the secret's name in Secrets Manager
      description: Database credentials
      encryption: kms             # optional: kms (the default), or sse for the AWS managed key
      kms_key_id: alias/my-app    # optional, with kms: an existing key (ID, ARN or alias) instead of a new one
      versions:                   # version IDs (or stages) in use
        version_a: 6324c1f6-e0eb-4066-af51-29059f772d48
      keys:                       # the fields of the secret's JSON value; none means plain text
        username_path: username
        certificate_path: certificate_b64
      permissions:                # optional: only these principals can read or change the secret
        restrict_to_roles: [my-app, my-deployer]
```

To add a secret: add it with `is_created_here: true`, run `plan` then `create`, set its real value in Secrets Manager,
record the new version ID under `versions`, then run `validate`.

`permissions` gives a secret created here a resource policy that denies reading, changing and deleting the secret, and
changing its policy, to every principal not in `restrict_to_users`, `restrict_to_roles`, `restrict_to_assumed_roles`
or `restrict_to_sso_policies` (permission set names). `extra_policy_statements` are added to the policy as they are.
List whoever runs yago and reads the secret, such as the Terraform role: anyone else loses access, and only a listed
principal can change the policy. `restrict_to_groups` is refused, as IAM groups aren't principals and a policy can't
match their members. `create` also applies the policy to existing secrets it created, but doesn't remove a policy when
`permissions` is removed.

Every command takes the desired state (`-d`) and the AWS region (`-r`), and reads the desired state's `terraform`
configuration: `-c`, or cloned as per the desired state. `-p` sets the AWS profile (default `$AWS_PROFILE`) and `-e`
the environment (default `all`).

| Command | What it does |
|---|---|
| `assemble -C <dir>` | Writes the assembled desired state and configuration to `<dir>`. Doesn't contact AWS. |
| `plan` | Shows the secrets `create` would create, and the resource policies it would apply. |
| `create` | Creates each of the region's `is_created_here` secrets that doesn't exist yet: first a KMS key of its own (`alias/<secret name>` with dots replaced by dashes, rotation on), unless `kms_key_id` names one or `encryption` is `sse`, then the secret, with the value `placeholder` in every field (base64-encoded for fields ending in `_b64`), and a resource policy if `permissions` is set. The alias of a key it creates must be one KMS accepts, so those secrets' names can't use `+`, `=` or `@`, and two of them can't share an alias. Existing secrets are left as they are, apart from their resource policy. Secrets not created here must already exist. `-n`, or `IS_DRY_RUN=1`, only shows what it would do. |
| `validate` | Reads each secret at the versions in `versions`, and fails if its fields don't match `keys`. |
| `destroy` | Asks, then immediately deletes the region's `is_created_here` secrets, with their replicas, KMS key and alias. It only deletes secrets `create` made, which have its `isCreatedHere` tag, and keeps a KMS key that isn't the secret's own. `-f` doesn't ask; `--dry-run` shows what it would do. |

`create` tags the secrets and their KMS keys as the awstagging Terraform provider would, from `project_properties`,
which merges `project_properties_global`, `_eco`, `_proj` and `_env` (each overriding the ones before). It needs
`company_name_short` (the tag prefix), `accounts_coding` (with the account's ID), `owner`, `cost_centre`,
`compliance`, `infra_environment`, `project_name_long` and `resource_set_long`, and also uses `app_environment`,
`app_ecosystem`, `role`, `description`, `custom_tags` and `custom_tags_verbatim`. As no Terraform is involved, there
are no TerraformModule or TerraformWorkspace tags.

### Bitbucket pipelines

`yago bb pipeline` (`yago bitbucket pipeline`, or `pl` for short) works with pipeline documents. A pipeline lists the
nodes of a stack whose parts live in different repositories, the templates of Bitbucket steps each node runs and the
nodes it waits for. `run` starts each node as its own Bitbucket Pipelines run in the node's repository, once everything
it depends on has succeeded:

```yaml
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      desiredstate: my-stack/cluster/deploy/desiredstate.yaml
      values:                               # read from each environment's configuration
        CLUSTER_NAME: cluster_name
      steps:                                # the templates this node runs, in order
        - template: templates/terraform-plan.yaml
        - template: templates/terraform-apply.yaml
    service:
      desiredstate: my-stack/service/deploy/desiredstate.yaml
      depends_on: [cluster]
      steps:
        - template: templates/terraform-plan.yaml
        - template: templates/terraform-apply.yaml
          approval: project_properties_env.infra_environment == "production"
        - template: templates/liveness.yaml
          if: project_properties_env.infra_environment == "production"
    smoke_test:
      depends_on: [service]
      inputs:
        URL: https://my-stack.example.com/health
      steps:
        - template: templates/smoke-test.yaml   # no desired state, so it runs once
```

A template is a plain list of Bitbucket steps. A node with a desired state runs each of its templates once per
environment given with `-e`, every environment taking a step before any of them moves on to the next. yago puts an
`export` line at the top of every step's script and after-script with `NODE`, `ENVIRONMENT`, `DESIREDSTATE` (the
desired state's path in the desired states repository), `AWS_ACCOUNT_ID` when the environment's configuration names one
as `project_properties_eco.aws_account_id`, and the node's `inputs` and `values`. It fills `$NODE` and `$ENVIRONMENT`
into each step's `name`, `deployment` and `environment` too, so `deployment: $ENVIRONMENT` deploys every environment to
its own. Bitbucket only lets a pipeline name a `deployment` once, so where a plan and its apply both need the
environment, use `environment` instead. yago also sets each step's `concurrency-group`, so only one run at a time
touches a desired state in an environment, or in every environment with `concurrency: per_desiredstate`.
`step_concurrency` runs that many environments side by side. A node without a desired state runs its templates once.

`if` and `approval` are read from each environment's configuration, the same way `values` are. Both are comparisons
like `path == "value"` or `path != "value"`, joined by `&&` and `||` and grouped with brackets, `&&` binding tighter
than `||` outside them. A template whose `if` is false in an environment is left out there, and one whose `approval`
holds waits for someone before its first step. Everything after that in the environment waits with it, and goes after
every step that doesn't wait, so dev never sits behind prod's approval. Bitbucket never sees a condition, yago works
them out when it writes the run, so a template of a node with a desired state sets no `trigger` of its own, the same as
no `concurrency-group`. A node left with nothing to run in the environments given isn't run at all, and what
depends on it goes ahead without it. A node whose run Bitbucket would refuse, one starting on a step that waits for
someone or with more than 100 steps, is refused before anything is sent.

A pipeline can take another pipeline's nodes with `includes`, so a way of deploying something is written once and
every service that deploys that way uses it. The included pipeline has the nodes, their steps and their order, but no
desired states, and the pipeline including it binds the nodes it wants to its own:

```yaml
pipeline:
  includes:
    ecs:
      path: pipelines/ecs-deploy.yaml       # relative to the pipelines repository, like a template
      desiredstates:
        cluster: my-service/cluster/deploy/desiredstate.yaml
        waf: my-service/waf/deploy/desiredstate.yaml
        service: my-service/service/deploy/desiredstate.yaml
      depends_on:
        service: [database]                 # nodes of this pipeline an included one waits for as well
  nodes:
    database:
      desiredstate: my-service/database/deploy/desiredstate.yaml
      steps:
        - template: templates/terraform-plan.yaml
        - template: templates/terraform-apply.yaml
    seed:
      desiredstate: my-service/seed/deploy/desiredstate.yaml
      depends_on: [ecs]                     # every node the ecs include brought in
      steps:
        - template: templates/seed.yaml
```

An included node is named after its include, `ecs_service` here, and from then on it's like any other node. A node can
also wait for a whole include by naming it, as `seed` does, so it doesn't need to know which node finishes last. Only
the nodes the include binds come in. One left out passes what it depends on to whatever depended on it, so with no
`alb` bound, the `waf` that waited for it waits for the `cluster` instead. An included pipeline can't include another
one, and a file that's only meant to be included is checked through the pipelines that include it, as on its own its
nodes have no desired states.

`wait_for_returned_status: false` starts a node's run without waiting for it. The node counts as succeeded once its run
has started, so what depends on it starts straight away, and `run` never sees how it went.

`wait_for_approval: false` waits for a node's run as far as its `approval`, then counts the node as succeeded. That suits
a plan with its apply held for someone, as a plan that fails still fails the node, but `run`'s own step doesn't keep
going, and billing, until they run the apply. What depends on the node starts without that apply, so leave it out where
something needs the apply first.

`--approval <template>` asks once for everything left waiting like that, instead of once for each run. When every run has
finished or is at its approval, yago starts one more pipeline in `--repo` from that template, and its steps get the runs
that are waiting as `WAITING_RUNS`. `approve` reads them from there and runs each one's manual step, once the ones it
depends on have finished:

```yaml
- step:
    name: Plans
    script:
      - yago bb pipeline approve --dry-run    # shows each run with its link
- step:
    name: Apply
    trigger: manual
    script:
      - yago bb pipeline approve --auto-approve
```

Every plan was made before the first apply, so an apply that plans again takes in what the ones before it changed. A run
can still be approved on its own, and `approve` then only waits for it. When an apply fails, nothing else in its stack
starts. Once it's been fixed and rerun, rerunning the approval's step carries on from there. A stack where something
failed before its approval isn't asked about at all.

Once a node fails, nothing else starts, whether it depends on that node or not. The runs already going are left to
finish, as stopping one partway could leave an apply half done and its state locked, and `run` waits for them before it
fails. `soft_fail: true` lets a node fail without that, what depends on it starts anyway and `run`'s result leaves it
out, so it suits a check whose failure shouldn't hold a deploy up. If `run` itself is stopped, by Ctrl-C or its step's
`max-time`, the runs it started carry on, a paused one can still be approved, nothing after them starts and its summary
is lost.

Finding the commit a root's tag or branch is at gets three attempts, so a dropped connection or Bitbucket being briefly
unwell doesn't fail a deploy. Starting a run only ever gets one, as a start that got no answer may have gone through all
the same.

| Command | What it does |
|---|---|
| `validate -f <pipeline>` | Checks the pipeline against its schema and that every node can start, and shows the order they start in. `-p` is where it reads its includes from, the current directory by default. |
| `assemble -f <pipeline> -e <env>` | Writes the Bitbucket pipeline each node would run to `-s` (default `.gitops/pipelines`), one file per node, and shows each node with what it waits for, where it runs and where its entry came from. Doesn't contact Bitbucket. |
| `run -f <pipeline> -e <env>` | Shows every run the same way, asks, then starts each node and waits, failing if any run fails. A node with a terraform component runs in that component's repository at the commit its tag or branch points at, and any other node in `--repo` at `--commit`. Every run gets `--commit` as the variable `DESIREDSTATES_COMMIT`. Once a node fails nothing else starts and the runs already going are waited for, unless the node has `soft_fail: true`, and one with `wait_for_returned_status: false` isn't waited for. `--approval` asks for one approval of everything left waiting. `-A` doesn't ask, and `--dry-run` only shows the runs. Needs `BITBUCKET_TOKEN`, a token that can read the nodes' repositories and run their pipelines. |
| `trigger` | Works out what a commit changed in the desired states repository, `-D` or the current directory, and starts the pipelines that deploy it the way `run` does, with a run for each environment. Compares `--commit` with the commit before it, or with `--since`. `--repo`, `-s`, `--approval`, `-A`, `--dry-run` and `BITBUCKET_TOKEN` are the same as `run`'s. |
| `approve` | Shows the runs in `WAITING_RUNS`, asks, then runs each one's manual step in order and waits, failing if any run fails. `-A` doesn't ask, and `--dry-run` only shows the runs. Needs `BITBUCKET_TOKEN`, a token that can run their pipelines. |

A node whose desired state pins a pipeline under `components.pipelines`, the same component the Concourse command
`yago cci` reads its pipelines from, runs as that pipeline file says at the pin's tag or branch. Its whole entry comes
from there, its `steps`, `depends_on`, `values` and the rest, and its templates' and includes' paths start from that
repository's root, so an included pipeline is read at the same tag. One desired states commit says exactly how each
node runs, the same way it pins the root and the configuration, and each node can be on its own version:

```yaml
desiredstate:
  components:
    pipelines:
      git:
        url: git@bitbucket.org:example/pipelines.git
        branch: ''
        tag: !!str 2026-12-01.1
        path: my-stack/pipeline.yaml        # the pipeline file the node's entry is in
```

The node needs the same name and desired state there as in the pipeline given with `-f`. `-p` points every node at a
pipelines repository's working directory instead, with their entries from `-f`, which is how to try changes that
aren't tagged yet. A node without a pin keeps its entry from `-f` and reads its templates from the current directory.
`-D` is the desired states repository's working directory, which the nodes' desired states are relative to. `-n` picks
nodes, every node when left out. In a Bitbucket pipeline, `--repo` and `--commit` default to the repository and commit
it runs on.

`trigger` starts the pipelines from a desired states commit, so nobody has to say what to deploy after a merge. It
works out which desired states the commit changed, and in which environments, then starts the pipeline each of them
pins. Every environment gets a run of its own, from its first step to its last. A commit that only moves `my-app`'s
configuration in prod starts one run:

```text
yago bb pipeline trigger will start these, each with DESIREDSTATES_COMMIT=3333333333333333333333333333333333333333
  - my-app_deploy_prod
      runs in example/terraform-my-app at 2026-12-01.1 (444444444444) for prod
      because its configuration changed
      entry from pipelines/terraform.yaml at 2026-12-01.1
      pipeline written to .gitops/pipelines/my-app_deploy_prod.yaml
```

An environment runs when its own configuration changed, or when something all the environments share did, such as the
root's tag, whether that's written in the desired state or in a part or a file it includes. When only the pipeline's
pin moved, it runs if its steps come out different, so a step added for prod doesn't deploy dev. A desired state that
pins no pipeline is left alone, one that's gone is never destroyed, and everything left out is shown with why.

Most projects are one root with a configuration for each environment, and they can all pin the same baseline, a
pipeline whose nodes name no desired state. The nodes run whichever desired state pins it:

```yaml
pipeline:
  nodes:
    terraform:
      steps:
        - template: templates/terraform-plan.yaml
        - template: templates/terraform-apply.yaml
          approval: project_properties_env.infra_environment == "production"
```

Projects on the same baseline have nothing to do with each other. Ones that pin the same stack wait for each other in
each environment as its `depends_on` says, when the same commit changes them, so every desired state a stack names has
to pin it. One that fails, or can't run at all, stops the rest of its stack in that environment and nothing else, and
`trigger` fails once everything else has finished. A desired state that's still there but that yago can't read any more
is one that can't run, never one that's gone. Only `--commit` and the commit before it are compared, so `--since` is
how to start what was held back before, or everything in a push of several commits.

### Examples

#### Basic Validation

```bash
yago ds validate configs/app.yaml
```

#### Assembling Multiple Files

```bash
yago ds assemble \
  configs/base.yaml \
  configs/environment.yaml \
  --output final-config.yaml
```

#### Promotion with Dry Run

```bash
yago ds promote \
  --aws-region eu-west-1 \
  --desiredstate-root staging/app.yaml \
  --desiredstate-destination-root production/app.yaml \
  --source-branch main \
  --target-branch main \
  --dry-run
```

Promote checks out `--source-branch` in the source's repository and loads the source with all its parts, then
checks out `--target-branch` and loads and writes the destination, as the Python gitops tool did. The source and
destination can be the same path on two branches. Dry runs check out the branches too, so they read the right
versions. If tracked files have uncommitted changes when a branch has to be checked out, promote stops. It never
stashes them. It also stops rather than overwrite an ignored file that the other branch tracks, and the branches must
be branches, tags or commits, not file names. If the destination's files or checked out commit change between the
comparison and the write, as they can while `--interactive` waits for answers, it writes nothing. It leaves the
target branch checked out with the promoted versions for you to commit.

## YAML Lookup Functions

The tool supports custom lookup functions in YAML files:

```yaml
schema: 2.0.0
namespace: yago
kind: DesiredState
desiredstate:
  meta:
    repo:
      git:
        url: "[[gitops.getEnvValue(REPO_URL, git@github.com:org/repo.git)]]"
        branch: "[[gitops.getEnvValue(BRANCH, main)]]"
        tag: ""
        watch: []
```

### Available Lookups

- `gitops.getEnvValue(VAR_NAME, default)`: Get environment variable with fallback
- `gitops.getYamlValue(path.to.value)`: Get value from YAML document

## Terraform Saved Plans

`yago tf plan` saves the plan in the code directory as `gitops.tf-provision.tfplan`, or as
`gitops.tf-destroy.tfplan` with `--plan-for-destroy`, the names the Python gitops tool used. `tf provision`,
`tf destroy --destroy-with-planfile` and `tf costs --use-planfile` look for that name first, then for `tfplan` or
`tfplan-destroy` in the code directory or under `.gitops`, as saved by older versions of yago. The plan's secret
references file is the one next to whichever plan is used.

## Terraform Secret Inputs

A Terraform configuration part can set Terraform variables from existing AWS Secrets Manager secrets with
`secret_variables`. The configuration holds references only; yago reads the values when Terraform runs.

```yaml
secret_variables:
  db_password:                # Terraform variable name
    secret_id: prod/app/db    # secret name or ARN (required)
    json_key: password        # optional: take one field of a JSON secret
  api_token:
    secret_id: prod/app/api-token
    version_stage: AWSPREVIOUS  # optional: version_stage or version_id, not both
```

- `yago tf assemble` removes `secret_variables` from `.gitops/configuration.tfvars.json` and writes the references
  to `.gitops/terraform-secrets.json`. Secret values are never written to `.gitops`.
- `plan`, `apply`, `destroy` and `import` read the secrets with `--aws-profile` and `--aws-region`, and pass each one as
  `TF_VAR_<name>`. Dry runs don't read them. Secret values are removed from the Terraform output yago shows, as are
  the lines of a multi-line secret. Lines shorter than 4 characters are only removed where they make up a whole line.
- A saved plan keeps the exact secret versions it was made with in `<plan file>.secrets.json`, as references, and
  applying that plan reads those versions even if the secret has changed since. If a saved plan has no references
  file but the configuration has secret inputs, or its references aren't pinned to versions, as in plans saved by
  older versions of yago, `apply` stops. Plan again with yago.
- A JSON field that isn't a string is passed as compact JSON, for Terraform variables of list, map or object type.
- Variable names may use letters, digits and underscores, and can't start with a digit. A variable can't be set both
  in the configuration and in `secret_variables`.

Terraform stores input variable values in saved plan files, and in state when resources use them. Declare these
variables `sensitive = true`, or `ephemeral = true` if nothing needs to keep the value.

## Terraform Backends

Every Terraform configuration needs to know where its state lives. So we declare the backend once per region with
`terraform_backend`, and yago works out the state key and writes the backend file for `init`.

But who makes the bucket the state goes in? `yago tf backend` does. It lists and describes the backends a
configuration has, and creates, updates and deletes the state bucket and its KMS key. Nothing is changed before it has
been shown and agreed to.

```bash
yago tf backend list     -d desiredstate.yaml -e dev
yago tf backend describe -d desiredstate.yaml -e dev -r eu-west-1
yago tf backend create   -d desiredstate.yaml -e dev -r eu-west-1 -n
yago tf backend create   -d desiredstate.yaml -e dev -r eu-west-1
yago tf backend update   -d desiredstate.yaml -e dev -r eu-west-1
yago tf backend delete   -d desiredstate.yaml -e dev -r eu-west-1
```

All of it is explained in [Terraform Backends](docs/TERRAFORM-BACKENDS.md), the declaration and the state key, how
the bucket is named, encrypted, tagged and protected, and what the commands will not do.

## Configuration

### Logging

Set log level with `--log-level` or `-v/--verbose`:

```bash
yago --log-level debug ds validate myfile.yaml
yago -v ds validate myfile.yaml  # Same as debug level
```

### Schema Validation

Specify schema version explicitly or let the tool auto-detect:

```bash
# Auto-detect (default)
yago ds validate myfile.yaml

# Explicit version
yago ds validate --schema-version 2.0.0 myfile.yaml
```

## Development

YAGO includes comprehensive development tools and quality assurance:

### Quick Setup

```bash
# Install dependencies and development tools
make deps
make pre-commit-install

# Run all linters
make lint

# Run tests
make test
```

### Building

Make is still used for local development and CI checks. GoReleaser is the source of truth for release builds and cross-platform release artifacts.

```bash
# Build for the current platform
make build

# Validate the GoReleaser configuration
make release-check

# Build release-style binaries without publishing
make release-build

# Build release archives and checksums without publishing
make release-snapshot
```

Do not use `make build-cross` for releases. It is retained for compatibility with the existing CI build job; release artifacts must be produced by GoReleaser so they receive the Git tag metadata, checksums, and Cosign signature bundle.

### Testing

```bash
# Run tests
make test

# Run tests with coverage
make test-coverage
```

### Contributing

1. Fork the repository
2. Create a feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

### Available Commands

```bash
make lint          # Run all linters (Go + YAML)
make lint-go       # Run Go-specific linters
make lint-yaml     # Run YAML linter
make lint-fix      # Auto-fix common issues
make security-scan # Run security vulnerability scan
make pre-commit-run # Run pre-commit hooks
```

### Dependencies

The pre-commit hooks shell out to the following tools, which must be installed and on `PATH`:

- [pre-commit](https://pre-commit.com/) - hook runner (`pip install pre-commit`)
- [golangci-lint](https://golangci-lint.run/) - Go meta-linter
- [goimports](https://pkg.go.dev/golang.org/x/tools/cmd/goimports) - Go import formatting (`go install golang.org/x/tools/cmd/goimports@latest`)
- [hadolint](https://github.com/hadolint/hadolint) - Dockerfile linting (runs via Docker)
- [yamlfmt](https://github.com/google/yamlfmt) - a tool for linting and formatting YAML files
- [detect-secrets](https://github.com/Yelp/detect-secrets) - secret scanning against `.secrets.baseline` (`pip install detect-secrets`)
- [gitleaks](https://github.com/gitleaks/gitleaks) - secret scanning
- Node.js - required by the `markdownlint-cli` hook (managed automatically by pre-commit's `nodeenv`)

### GitHub Actions release configuration

The release workflow requires no custom repository secret or environment variable. It uses the automatically provided `GITHUB_TOKEN` to publish the GitHub Release and GitHub OIDC to create a keyless Cosign signature.

The workflow declares these permissions itself:

- `contents: write` - publish release artifacts
- `id-token: write` - obtain the OIDC identity used by Cosign

If repository or organization policy restricts GitHub Actions, allow Actions to run and allow the workflow to use write permissions. Do not add `COSIGN_PRIVATE_KEY`, a Cosign password, or a `COSIGN_EXPERIMENTAL` variable for this setup.

For detailed development setup, see [DEVELOPMENT.md](docs/DEVELOPMENT.md).

## Documentation

- **[Schema System](docs/SCHEMAS.md)** - Complete guide to YAGO's schema system, including:
  - Core embedded schemas and plugin architecture
  - Creating custom schemas for your organization
  - Configuring schema paths with `schema-config.json`
  - Best practices and troubleshooting
  
- **PropertyWrappers Architecture**:
  - **[Quick Reference](docs/PROPERTY-WRAPPERS-QUICK-REF.md)** - TL;DR cheat sheet for `assembledMeta` vs `contentForConsumption`
  - **[Design Document](docs/PROPERTY-WRAPPERS-DESIGN.md)** - Detailed architecture guide and rationale
  - **[Data Flow Diagrams](docs/PROPERTY-WRAPPERS-FLOW.md)** - Visual flow of how documents are loaded and assembled
  
- **[Terraform Backends](docs/TERRAFORM-BACKENDS.md)** - Declaring the backend once per region, and the state bucket commands

- **[Development Guide](docs/DEVELOPMENT.md)** - Development setup, tools, and workflows

## Architecture

```
yago/
├── cmd/yago/               # Main CLI entry point
├── internal/
│   ├── cli/                # CLI framework setup
│   ├── core/               # Core business logic
│   ├── parser/             # YAML parsing and lookups
│   ├── property/           # Property access utilities
│   ├── repo/               # Git repository operations
│   ├── schema/             # Schema validation and discovery
│   └── utils/              # Utility packages
│       ├── command/        # Command execution
│       ├── errors/         # Error handling
│       └── logging/        # Custom logging
├── pkg/
│   ├── desiredstate/       # Desiredstate commands and service
│   ├── wrapper/            # Wrapper orchestration
│   ├── terraform/          # Terraform integration
│   ├── concourse/          # Concourse CI integration
│   ├── secretsmanager/     # AWS Secrets Manager integration
│   └── aws/                # AWS clients (ECR, S3, Secrets Manager)
├── assets/
│   └── schemas/            # Embedded JSON schemas (1.0.0, 2.0.0)
├── tests/                  # Integration test assets
├── docs/                   # Documentation
├── .github/workflows/      # CI/CD pipelines
│   ├── lint.yml            # Linting (PR)
│   ├── ci.yml              # Unit tests + build, affected packages (PR)
│   ├── bdd-pr.yml          # BDD tests, affected packages (PR)
│   ├── coverage.yml        # Nightly full suite + coverage (main)
│   └── release.yml         # Release (tags)
├── .golangci.yml          # Go linting configuration
├── .yamllint.yaml         # YAML linting configuration
├── .pre-commit-config.yaml # Pre-commit hooks
├── Makefile              # Build automation
└── go.mod                # Go module definition
```

## Testing

### Behavioral BDD Tests

This project uses comprehensive behavioral BDD (Behavior-Driven Development) tests following a Cucumber-like contract pattern.

**Test Coverage:**

- **68 behavioral contracts** across all application layers (including 4 load/stress tests)
- **160+ sub-tests** with 100% pass rate
- **6,500+ lines** of behavioral documentation
- **10 performance benchmarks** tracking memory and execution time
- **Test helpers package** with 24 utility functions reducing boilerplate by 62%

**Test Layers:**

- Parser Layer (42 contracts): Core parsing, error handling, configuration filtering
- Service Layer (7 contracts): Business logic, operations, command integration
- CLI Layer (5 contracts): Command parsing, flag handling, environment selection
- Integration Layer (7 contracts): Actual binary execution, version/help commands, performance
- Workflow Layer (5 contracts): End-to-end workflows, error propagation, complete pipelines
- Multi-Environment & Error Recovery (4 contracts): Environment inheritance, promotion, error recovery
- **Load & Stress Testing (4 contracts)**: Large files (1-10MB), scalability (100-1000 components), concurrency (10-100 operations), memory pressure

**📚 Complete Testing Documentation Hub:** [docs/testing/README.md](docs/testing/README.md)

**Quick Start:**

```bash
# All behavioral contracts
go test -v ./... -run "BehavioralBDD"

# Specific layer
go test -v ./pkg/desiredstate -run "TestParser.*BehavioralBDD"   # Parser
go test -v ./pkg/desiredstate -run "TestService.*BehavioralBDD"  # Service
go test -v ./internal/cli -run "BehavioralBDD"                   # CLI
go test -v ./cmd/yago -run "TestCLI.*BehavioralBDD"              # Integration
go test -v ./cmd/yago -run "TestWorkflow.*BehavioralBDD"         # Workflows
go test -v ./cmd/yago -run "Test(MultiEnv|ErrorRecovery).*BehavioralBDD"  # Multi-env
go test -v ./pkg/desiredstate -run "TestLoadStress.*BehavioralBDD"  # Load/Stress

# With coverage
go test -v -coverprofile=coverage.out ./... -run "BehavioralBDD"
go tool cover -html=coverage.out

# Performance benchmarks
go test -bench=. -benchmem ./pkg/desiredstate
```

**Documentation:**

- **[Testing Hub](docs/testing/README.md)** - Complete testing documentation index
- **[Quick Reference](docs/testing/QUICK_REFERENCE.md)** - Common commands and troubleshooting
- **[Tutorial](docs/testing/TUTORIAL.md)** - Step-by-step guide for writing tests
- **[Test Catalog](docs/testing/BEHAVIORAL_BDD_CATALOG.md)** - Complete catalog of all 68 contracts
- **[Test Helpers](pkg/desiredstate/testhelpers/README.md)** - Reusable test utilities (62% code reduction)
- **[Coverage Tracking](docs/COVERAGE_TRACKING.md)** - CI/CD coverage integration and quality gates

### Code Coverage

yago maintains comprehensive code coverage with automated tracking and quality gates:

**Coverage Goals:**

- **Overall Coverage**: ≥ 70% (enforced via CI/CD)
- **Critical Packages**: ≥ 80% (desiredstate, parser)
- **Daily Trend Tracking**: Historical coverage data in `.coverage-history/`
- **Multiple Strategies**: Full, behavioral BDD, package-specific, trend analysis

**View Coverage Locally:**

```bash
# Generate full coverage report
go test -v -coverprofile=coverage.out -covermode=atomic ./...

# View summary
go tool cover -func=coverage.out | grep total:

# Interactive HTML report
go tool cover -html=coverage.out -o coverage.html
open coverage.html  # macOS / xdg-open coverage.html on Linux
```

**CI/CD Integration:**

- **Automated Coverage Workflow**: Runs on every push/PR
- **Quality Gate**: PRs blocked if coverage < 70%
- **Codecov Integration**: Coverage visualization and PR comments
- **Coverage Badges**: Dynamic badges showing current coverage percentage
- **Trend Tracking**: Daily coverage history stored in repository

**📊 Complete Coverage Documentation:** [docs/COVERAGE_TRACKING.md](docs/COVERAGE_TRACKING.md)

## License

This project is licensed under the same terms outlined in the [LICNSE](license) file.

## Support

For questions and support, please open an issue in the [GitHub repository](https://github.com/danieleborsaro/yago/issues).
