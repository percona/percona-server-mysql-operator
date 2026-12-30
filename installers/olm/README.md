# Percona Operator for MySQL OLM bundles

This directory contains the automation used to generate, validate, build, publish,
and deploy OLM bundle content for the Percona Operator for MySQL based on Percona
Server for MySQL.

Two bundle types are supported:

- `community`
- `certified`

Both bundle types support every install mode and declare both
`clusterPermissions` (from `deploy/cw-rbac.yaml`) and `permissions` (from
`deploy/rbac.yaml`). Each bundle lets OLM upgrade every older version straight
to it, but the two catalog types need different fields:

- community bundles set `olm.skipRange: <x.y.z`. Community catalogs build the
  upgrade graph in semver mode, so the range only adds shortcuts.
- certified bundles set `spec.skips` with every older version
  (`percona-server-mysql-operator-certified.vX.Y.Z`) and no `olm.skipRange`.
  The certified catalog builds the graph in replaces mode, where only the
  bundles named in `replaces` or `spec.skips` stay in the channel.

`spec.skips` lists every `vX.Y.Z` git tag from `REDHAT_SKIPS_MIN_VERSION`
(default `1.0.0`, the first certified version) up to, but not including, the
bundle version. The tags must be present locally (`git fetch --tags`):
generation fails when a version after the first finds none.

## Requirements

Install the host tools checked by `make`:

```bash
gawk
yq
yamllint
envsubst
kubectl
docker
```

The Makefile downloads the OLM helper tools into:

```text
installers/olm/tools/<os>-<arch>
```

```bash
make tools
```

Downloaded tools:

- `jq`
- `operator-sdk`
- `opm`

## Variables

Most workflows only require `VERSION`. It defaults to the branch name on a
release branch (for example `release-1.3.1`), and otherwise to the operator
version in `../../pkg/version/version.txt`.

```bash
export VERSION=1.3.1
```

Useful optional variables:

| Variable | Description | Example |
| --- | --- | --- |
| `CSV_VERSION` | CSV version. Defaults to the `x.y.z` parsed from `VERSION`. | `1.3.1` |
| `REGISTRY` | Registry used for operator, bundle, and catalog images. | `docker.io` |
| `PROD_REPOSITORY` | Repository namespace used for production bundle images. | `percona` |
| `DEV_REPOSITORY` | Repository namespace used for development bundle images and all catalog images. | `perconalab` |
| `BUNDLE_DEV_REPO` | Repository used by development bundle images. | `docker.io/perconalab/percona-server-mysql-operator` |
| `BUNDLE_PROD_REPO` | Repository used by production bundle images. | `docker.io/percona/percona-server-mysql-operator` |
| `CATALOG_REPO` | Repository used to build, push and apply catalog images, for both development and release targets. | `docker.io/perconalab/percona-server-mysql-operator` |
| `BUNDLE_PLATFORM` | Platform used when building current bundle images locally. | `linux/amd64` |
| `BUNDLE_PACKAGE_CHANNEL` | Package channel used for the generated current bundle. | `stable` |
| `CONFIRM_PUSH` | Ask for confirmation before pushing bundle and catalog images. Set to `0` for non-interactive runs. | `1` |
| `CATALOG_BUNDLE_LIMIT` | Number of previous OperatorHub bundle versions to include in rendered catalogs, in addition to the current release bundle. Ignored when `CATALOG_PREVIOUS_MINORS` is set. | `2` |
| `CATALOG_PREVIOUS_MINORS` | Include every previous OperatorHub version of the N newest minor lines older than the current one, all patches included, plus older patches of the current minor line, instead of a fixed number of versions. Versions newer than the current one are ignored. Empty by default. | `2` |
| `CATALOG_PLATFORM` | Platform used when building previous OperatorHub bundle images and catalog images. | `linux/amd64` |
| `CATALOG_BUILD_PUSH` | Build and push catalog images during deploy targets when enabled. | `1` |
| `BUNDLE_SKIP_DIGEST_FAILURE` | Continue certified bundle generation when a digest cannot be resolved. Missing digests are rendered as `<DIGEST>`. | `1` |
| `BUNDLE_DEV_IMAGES` | Set by the development targets (`bundle/<type>`, `deploy/<type>`): a certified image whose Red Hat digest cannot be resolved is replaced by the development image from `../../e2e-tests/release_versions`, so the example CR of an unreleased version is deployable. Production targets leave it unset. | `1` |

OpenShift versions are resolved from `../../e2e-tests/release_versions` and used
to render `com.redhat.openshift.versions`.

Override only when necessary:

```bash
export OPENSHIFT_VERSIONS="v4.19-v4.22"
```

## Example images

The CSV `alm-examples` are built from `deploy/cr.yaml`,
`deploy/backup/backup.yaml` and `deploy/backup/restore.yaml`. The images of the
`PerconaServerMySQL` example come from the bundle type:

- `community` uses the images from `../../e2e-tests/release_versions`. MySQL,
  router, and backup use the MySQL release line of `deploy/cr.yaml` (for
  example `IMAGE_MYSQL84`, `IMAGE_ROUTER84`, and `IMAGE_BACKUP84`).
- `certified` uses the Red Hat images of the same release line and also sets
  `spec.initContainer` to the certified operator image.

Both set `spec.backup.pitr.binlogServer.image`, so the example is complete when
PITR is enabled from the OpenShift console.

---

# Development

Development bundle targets generate bundle directories only. Build bundle
images explicitly with `make build/<type>` and push existing local images with
`make push/<type>`.

Development catalog sources use `CATALOG_ENV=dev` by default, while package
names keep the production names. Release targets override `CATALOG_ENV=prod`.

Packages:

- `percona-server-mysql-operator`
- `percona-server-mysql-operator-certified`

Catalog sources:

- `community-dev`
- `certified-dev`

## Generate bundles

```bash
make bundles VERSION=1.3.1
make bundle/community VERSION=1.3.1
make bundle/certified VERSION=1.3.1
```

## Build bundle images

Build a generated bundle image locally:

```bash
make build/community VERSION=1.3.1
make build/certified VERSION=1.3.1
```

## Push bundle images

Push an existing generated bundle image:

```bash
make push/community VERSION=1.3.1
make push/certified VERSION=1.3.1
```

The manual development bundle workflow is:

```text
make bundle/community
    ↓
make build/community
    ↓
make push/community
```

## Build catalogs

Catalog build targets render and push the catalog image to `CATALOG_REPO`
with the `-dev-catalog` suffix. The current release bundle image must already
exist in `BUNDLE_DEV_REPO` with the normal bundle tag.

For the latest `CATALOG_BUNDLE_LIMIT` previous versions already published in
OperatorHub, `build-catalog.sh` downloads the bundle manifests from the GitHub
community or certified OperatorHub repositories, builds bundle images with the
`-dev-catalog` suffix, and pushes them before rendering the catalog.

With the default `CATALOG_BUNDLE_LIMIT=2`, each catalog contains:

```text
current release bundle
latest previous GitHub OperatorHub bundle
second latest previous GitHub OperatorHub bundle
```

For example, with `VERSION=1.3.1` and previous GitHub versions `1.3.0` and
`1.2.0`, the community catalog uses:

```text
docker.io/perconalab/percona-server-mysql-operator:1.3.1-community-bundle
docker.io/perconalab/percona-server-mysql-operator:1.3.0-community-bundle-dev-catalog
docker.io/perconalab/percona-server-mysql-operator:1.2.0-community-bundle-dev-catalog
```

To include whole minor lines instead, set `CATALOG_PREVIOUS_MINORS`. With
`VERSION=1.4.0`, `CATALOG_PREVIOUS_MINORS=2` and previous GitHub versions
`1.1.0`, `1.2.0`, `1.3.0` and `1.3.1`, the catalog gets `1.2.0`, `1.3.0`
and `1.3.1`. The build stops when OperatorHub has fewer minor lines than
requested.

The certified catalog follows the same pattern:

```text
docker.io/perconalab/percona-server-mysql-operator:1.3.1-certified-bundle
docker.io/perconalab/percona-server-mysql-operator:1.3.0-certified-bundle-dev-catalog
docker.io/perconalab/percona-server-mysql-operator:1.2.0-certified-bundle-dev-catalog
```

All bundles are rendered into one channel, as in the published catalogs.
`BUNDLE_PACKAGE_CHANNEL` sets its name (`stable` by default). Each version
skips every older one (`olm.skipRange` in community catalogs, `spec.skips` in
certified ones), so OLM upgrades any older version straight to the newest.

```bash
make catalog-build-push/community VERSION=1.3.1
make catalog-build-push/certified VERSION=1.3.1
```

## Personal catalog testing

Override `DEV_REPOSITORY` to build and push development bundles and catalog
images to a personal repository namespace. Use `CATALOG_NAMESPACE=olm` on
clusters where the OpenShift console reads the software catalog from `olm`.

```bash
make deploy/community \
  VERSION=1.3.1 \
  CSV_VERSION=1.3.1 \
  DEV_REPOSITORY=my-repository \
  CATALOG_NAMESPACE=olm
```

This publishes images such as:

```text
docker.io/my-repository/percona-server-mysql-operator:1.3.1-community-bundle
docker.io/my-repository/percona-server-mysql-operator:1.3.0-community-bundle-dev-catalog
docker.io/my-repository/percona-server-mysql-operator:community-dev-catalog
```

## Deploy catalogs

Deploy generates the bundle, builds and pushes the current bundle image, builds
and pushes the catalog image, and applies the CatalogSource.

```bash
make deploy/community VERSION=1.3.1
make deploy/certified VERSION=1.3.1
make deploy VERSION=1.3.1
```

After deployment, verify the packages:

```bash
kubectl get packagemanifest percona-server-mysql-operator -n openshift-marketplace
kubectl get packagemanifest percona-server-mysql-operator-certified -n openshift-marketplace
```

or search in the OpenShift console for:

```text
Percona Operator for MySQL based on Percona Server for MySQL
```

On a Kubernetes cluster without OLM (not OpenShift), install it first:

```bash
make install-olm
```

---

# Release (`*-prod`)

Release targets use the `-prod` suffix.

## Generate release bundles

```bash
make bundles-prod VERSION=1.3.1
make bundle-prod/community VERSION=1.3.1
make bundle-prod/certified VERSION=1.3.1
```

## Deploy release catalogs

Release deploy targets generate production bundles, build and push production
bundle images, and build and push catalog images through
`build-catalog.sh build` when `CATALOG_BUILD_PUSH=1`. Catalog images use
`CATALOG_REPO` with the `-prod-catalog` suffix; production deploys switch the
bundle image repository to `BUNDLE_PROD_REPO`.

```bash
make deploy-prod/community VERSION=1.3.1
make deploy-prod/certified VERSION=1.3.1
make deploy-prod VERSION=1.3.1
```

Build a production bundle image manually:

```bash
make build-prod BUNDLE_TYPE=community VERSION=1.3.1
make build-prod BUNDLE_TYPE=certified VERSION=1.3.1
```

Push a production bundle image manually:

```bash
make push-prod BUNDLE_TYPE=community VERSION=1.3.1
make push-prod BUNDLE_TYPE=certified VERSION=1.3.1
```

Each deploy performs the complete release workflow:

```text
generate production bundle
    ↓
build production bundle image
    ↓
push production bundle image
    ↓
build and push catalog image pointing to the production bundle
    ↓
apply CatalogSource
```

Unlike the development targets, release bundles use the production package names:

- `percona-server-mysql-operator`
- `percona-server-mysql-operator-certified`

Before a release, update `spec.description` in `bundle.csv.yaml` with the
features added in the release.

---

# Validation

Validate every generated bundle:

```bash
make validate VERSION=1.3.1
```

Or validate a single bundle:

```bash
make validate/community VERSION=1.3.1
make validate/certified VERSION=1.3.1
```

Validation uses:

- `validate-image.sh`
- `validate-directory.sh`

---

# Certified Metadata

Certified bundles resolve image metadata and related image digests through
`distributions/certified.sh`, from the Red Hat catalog API and the image
versions in `../../e2e-tests/release_versions`.

Generated certified bundle files are written under:

```text
installers/olm/bundles/certified
```

The bundle image tag still uses the public `certified` name, for example:

```text
<BUNDLE_PROD_REPO>:1.3.1-certified-bundle
```

Related images use these Red Hat tags, where `<release>` is `CSV_VERSION`:

| Related image | Red Hat tag |
| --- | --- |
| `operator` | `<release>` in `percona/percona-server-mysql-operator` |
| `mysql9.7`, `mysql8.4`, `mysql8.0` | `<release>-ps-<tag>` |
| `router9.7`, `router8.4`, `router8.0` | `<release>-router-<tag>` |
| `backup9.7`, `backup8.4`, `backup8.0` | `<release>-backup-<tag>` |
| `logcollector` | `<release>-logcollector-<tag>` |
| `toolkit`, `pmm3`, `haproxy`, `orchestrator`, `binlog-server` | `<release>-<name>` |

`<tag>` is the tag of the matching image in `release_versions`. Every image
except the operator lives in `percona/percona-server-mysql-operator-containers`.

Bundle generation fails when:

- a required image is missing from `release_versions`;
- a certified image tag does not match the expected pattern;
- a digest cannot be resolved, unless `BUNDLE_DEV_IMAGES=1` or
  `BUNDLE_SKIP_DIGEST_FAILURE=1` is set.

Development targets set `BUNDLE_DEV_IMAGES=1`: an image whose digest cannot be
resolved, which is every image of an unreleased version, is replaced by the
development image from `../../e2e-tests/release_versions`, so the dev catalog's
example CR deploys. Production targets fail instead.

When `BUNDLE_SKIP_DIGEST_FAILURE=1`, missing digests are rendered as
`<DIGEST>` and reported in the build output.

To pin a digest manually, set `REDHAT_IMAGE_DIGEST_<NAME>`, where `<NAME>` is
the related image name in upper case with other characters replaced by `_`:

```bash
export REDHAT_IMAGE_DIGEST_OPERATOR=sha256:...
export REDHAT_IMAGE_DIGEST_MYSQL8_4=sha256:...
```

---

# Cleanup

Remove generated bundles, catalogs, and downloaded tools:

```bash
make clean
```

Display all available targets:

```bash
make help
```
