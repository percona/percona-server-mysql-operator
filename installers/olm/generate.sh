#!/usr/bin/env bash
set -euo pipefail
shopt -s inherit_errexit 2>/dev/null || true

DISTRIBUTION="${1:?Distribution argument required (community|certified)}"

cd "${BASH_SOURCE[0]%/*}"

sed=$(command -v gsed || command -v sed)
date=$(command -v gdate || command -v date)
repo_root="$(cd ../.. && pwd)"
release_versions_file="${repo_root}/e2e-tests/release_versions"
bundle_name="${BUNDLE_NAME:-${DISTRIBUTION}}"
bundle_directory="bundles/${bundle_name}"

# Used as the package name, the CSV name stem and the CSV file stem.
component_name="percona-server-mysql-operator"

relatedImages="[]"
skips="[]"
containerImage=""
distribution_data="{}"

log() {
	echo >&2 "[olm] $*"
}

abort() {
	echo >&2 "[olm] ERROR: $*"
	exit 1
}

debug() {
	if [[ ${OLM_VERBOSE:-0} == "1" || ${OLM_VERBOSE:-false} == "true" ]]; then
		log "$@"
	fi
}

run_quiet() {
	local description="$1"
	shift

	if [[ ${OLM_VERBOSE:-0} == "1" || ${OLM_VERBOSE:-false} == "true" ]]; then
		"$@"
		return
	fi

	local capture_file
	capture_file="$(mktemp)"

	"$@" >"${capture_file}" 2>&1 && {
		rm -f "${capture_file}"
		return
	}

	cat "${capture_file}" >&2
	rm -f "${capture_file}"
	abort "${description} failed"
}

require() {
	command -v "$1" >/dev/null 2>&1 || abort "$1 not found in PATH"
}

sed_in_place() {
	local expression="$1"
	local file="$2"
	local tmp_file

	tmp_file="$(mktemp)"
	"$sed" "$expression" "$file" >"$tmp_file"
	mv "$tmp_file" "$file"
}

check_tools() {
	local command

	for command in gawk yq jq yamllint envsubst; do
		require "$command"
	done
}

release_version_value() {
	local key="$1"

	local version
	version="$(awk -F= -v key="${key}" '$1 == key { print $2 }' "${release_versions_file}" \
		| tr -d '"' \
		| tail -1)"

	if [[ -z ${version} ]]; then
		abort "Missing ${key} in ${release_versions_file}"
	fi

	echo -n "${version}"
}

# An image reference with a registry host: docker.io/ is added when it has none.
qualified_image() {
	local image="$1"

	case "${image}" in
		*.*/* | *:*/* | localhost/*) echo -n "${image}" ;;
		*) echo -n "docker.io/${image}" ;;
	esac
}

# The MySQL release line of the deploy/cr.yaml example: 8.4 for both
# percona/percona-server:8.4.13-13.1 and perconalab/...:main-psmysql8.4.
mysql_pillar() {
	local image

	image="$(yq eval '.spec.mysql.image' "${repo_root}/deploy/cr.yaml")"
	grep -oE '[0-9]+\.[0-9]+' <<<"${image##*:}" | head -1
}

resolve_openshift_versions() {
	local openshift_min
	local openshift_max

	if [[ -n ${OPENSHIFT_VERSIONS:-} ]]; then
		echo -n "${OPENSHIFT_VERSIONS}"
		return
	fi

	[[ -f ${release_versions_file} ]] \
		|| abort "OPENSHIFT_VERSIONS is not set and ${release_versions_file} does not exist"

	openshift_min="$(release_version_value "OPENSHIFT_MIN" | awk -F. '{ print "v" $1 "." $2 }')"
	openshift_max="$(release_version_value "OPENSHIFT_MAX" | awk -F. '{ print "v" $1 "." $2 }')"

	[[ -n ${openshift_min} && -n ${openshift_max} ]] \
		|| abort "OPENSHIFT_MIN and OPENSHIFT_MAX must be set in ${release_versions_file}"

	echo -n "${openshift_min}-${openshift_max}"
}

load_distribution_hooks() {
	local hook_file="distributions/${DISTRIBUTION}.sh"
	local hook

	[[ ${DISTRIBUTION} == "community" || ${DISTRIBUTION} == "certified" ]] \
		|| abort "Unknown distribution: ${DISTRIBUTION}"
	[[ -f ${hook_file} ]] || abort "Distribution hooks not found: ${hook_file}"

	log "Loading distribution hooks from ${hook_file}"
	# shellcheck source=/dev/null
	source "${hook_file}"

	for hook in build_distribution_data distribution_package_name customize_csv; do
		declare -F "${hook}" >/dev/null || abort "Missing distribution hook: ${hook}"
	done
}

# Both clusterPermissions (from cw-rbac.yaml) and permissions (from rbac.yaml)
# are generated. The deploy files are read, never modified.
render_operator_manifests() {
	log "Reading operator manifests from deploy/"

	yq eval '. | select(.kind == "Deployment")' "${repo_root}/deploy/operator.yaml" >operator_deployments.yaml
	yq eval '. | select(.kind == "ServiceAccount")' "${repo_root}/deploy/rbac.yaml" >operator_accounts.yaml
	yq eval '. | select(.kind == "ClusterRole")' "${repo_root}/deploy/cw-rbac.yaml" >operator_cluster_roles.yaml
	yq eval '. | select(.kind == "Role")' "${repo_root}/deploy/rbac.yaml" >operator_ns_roles.yaml
}

create_bundle_directory() {
	log "Creating bundle directory ${bundle_directory}"

	rm -rf "${bundle_directory}"
	install -d \
		"${bundle_directory}/manifests" \
		"${bundle_directory}/metadata"
}

render_bundle_metadata() {
	log "Rendering bundle metadata"

	export package="${PACKAGE_NAME_OVERRIDE:-$(distribution_package_name)}"
	export package_channel="${BUNDLE_PACKAGE_CHANNEL:-stable}"
	export openshift_supported_versions
	openshift_supported_versions="$(resolve_openshift_versions)"

	yq eval '
		.annotations["operators.operatorframework.io.bundle.channels.v1"] = env(package_channel) |
		.annotations["operators.operatorframework.io.bundle.channel.default.v1"] = env(package_channel) |
		.annotations["operators.operatorframework.io.bundle.package.v1"] = env(package) |
		.annotations["com.redhat.openshift.versions"] = env(openshift_supported_versions) |
		.annotations["org.opencontainers.image.authors"] = "info@percona.com" |
		.annotations["org.opencontainers.image.url"] = "https://percona.com" |
		.annotations["org.opencontainers.image.vendor"] = "Percona"
	' bundle.annotations.yaml >"${bundle_directory}/metadata/annotations.yaml"
}

render_bundle_dockerfile() {
	local labels

	labels="$(yq eval -r '.annotations | to_entries | map("LABEL " + .key + "=" + (.value | tojson)) | join("\n")' \
		"${bundle_directory}/metadata/annotations.yaml")"

	labels="${labels}
LABEL com.redhat.delivery.backport=true
LABEL com.redhat.delivery.operator.bundle=true"

	LABELS="${labels}" envsubst <bundle.Dockerfile >"${bundle_directory}/Dockerfile"
	awk '{gsub(/^[ \t]+/, "    "); print}' "${bundle_directory}/Dockerfile" >"${bundle_directory}/Dockerfile.new"
	mv "${bundle_directory}/Dockerfile.new" "${bundle_directory}/Dockerfile"
}

write_crd_manifests() {
	local crd_names

	log "Writing CRD manifests"

	crd_names="$(yq eval -o=tsv '.metadata.name' "${repo_root}/deploy/crd.yaml")"

	gawk -v names="${crd_names}" -v bundle_directory="${bundle_directory}" '
BEGIN {
    split(names, name_array, " ");
    idx=1;
}
/apiVersion: apiextensions.k8s.io\/v1/ {
    if (idx in name_array) {
        current_file = bundle_directory "/manifests/" name_array[idx] ".crd.yaml";
        idx++;
    } else {
        current_file = bundle_directory "/unnamed_" idx ".yaml";
        idx++;
    }
}
{
    if (current_file != "") {
        print > current_file;
    }
}
' "${repo_root}/deploy/crd.yaml"

	find "${bundle_directory}/manifests" -type f -name "*.crd.yaml" -print0 | while IFS= read -r -d '' file; do
		# shellcheck disable=SC2016
		sed_in_place '1s/^/---\
/; ${/^---$/d;}' "$file"
	done
}

validate_manifest_inputs() {
	yq eval -i '[.]' operator_deployments.yaml
	yq eval 'length == 1' operator_deployments.yaml --exit-status >/dev/null \
		|| abort "expected exactly one deployment: $(yq eval . operator_deployments.yaml)"

	yq eval -i '[.]' operator_accounts.yaml
	yq eval 'length == 1' operator_accounts.yaml --exit-status >/dev/null \
		|| abort "too many service accounts: $(yq eval . operator_accounts.yaml)"

	# Wrap roles into arrays.
	yq eval-all '[.]' operator_cluster_roles.yaml >operator_cluster_roles_arr.yaml
	mv operator_cluster_roles_arr.yaml operator_cluster_roles.yaml
	yq eval-all '[.]' operator_ns_roles.yaml >operator_ns_roles_arr.yaml
	mv operator_ns_roles_arr.yaml operator_ns_roles.yaml
}

prepare_distribution() {
	distribution_data="$(build_distribution_data)" || exit $?

	jq -e '
		(.images | type == "object") and
		((["operator", "mysql", "router", "backup", "haproxy", "orchestrator", "pmm", "toolkit", "logcollector", "binlogServer"]
			- (.images | keys)) | length == 0)
	' >/dev/null <<<"${distribution_data}" \
		|| abort "Distribution data is missing required images"

	jq -e '[.images[] | select(type != "string" or . == "")] | length == 0' >/dev/null <<<"${distribution_data}" \
		|| abort "Distribution data has empty images: $(jq -c '.images | with_entries(select(.value == "" or .value == null)) | keys' <<<"${distribution_data}")"

	containerImage="$(jq -er '.images.operator' <<<"${distribution_data}")"
	relatedImages="$(jq -c '.relatedImages // []' <<<"${distribution_data}")"
	skips="$(jq -c '.skips // []' <<<"${distribution_data}")"
}

build_examples() {
	local examples_json

	examples_json=$(jq -n "[
	  $(yq eval -o=json "${repo_root}/deploy/cr.yaml"),
	  $(yq eval -o=json "${repo_root}/deploy/backup/backup.yaml"),
	  $(yq eval -o=json "${repo_root}/deploy/backup/restore.yaml")
	]") || return

	# Set the example crVersion to the bundle version and the images to the ones
	# of the bundle. Certified bundles also set initContainer to the certified
	# operator image, after upgradeOptions.
	examples_json="$(jq \
		--argjson data "${distribution_data}" \
		--arg version "${CSV_VERSION:-${VERSION}}" \
		'($data.images) as $images
		| map(
			if .kind == "PerconaServerMySQL" then
				.spec.crVersion = $version
				| .spec.mysql.image = $images.mysql
				| .spec.proxy.haproxy.image = $images.haproxy
				| .spec.proxy.router.image = $images.router
				| .spec.orchestrator.image = $images.orchestrator
				| .spec.pmm.image = $images.pmm
				| .spec.backup.image = $images.backup
				| .spec.toolkit.image = $images.toolkit
				| .spec.logcollector.image = $images.logcollector
				| .spec.backup.pitr.binlogServer.image = $images.binlogServer
				| if ($data.initContainer // false) then
					.spec.initContainer = {image: $images.operator}
					| .spec = (
						.spec as $spec
						| ($spec | del(.initContainer) | to_entries) as $entries
						| ($entries | map(.key) | index("upgradeOptions")) as $at
						| if $at == null then
							$spec
						else
							(
								$entries[:$at + 1]
								+ [{key: "initContainer", value: $spec.initContainer}]
								+ $entries[$at + 1:]
							) | from_entries
						end
					)
				else
					.
				end
			else
				.
			end
		)' <<<"${examples_json}")" || return

	# The OpenShift console fills CRD defaults into alm-examples, creating optional
	# objects whose required fields have no default. An explicit null on the
	# outermost absent object prevents that.
	jq 'map(
		if .kind == "PerconaServerMySQL" then
			.spec.orchestrator.failover = null
			| .spec.backup.pitr.binlogServer = {
				image: .spec.backup.pitr.binlogServer.image,
				keyringSecret: null,
				storage: { encryption: null, s3: { caBundle: null } }
			}
			| .spec.backup.storages["s3-us-west"].s3.caBundle = null
			| .spec.backup.storages["s3-us-west"].encryptionKeySecret = null
			| .spec.backup.encryptionKeySecret = null
			| .spec = (
				(.spec | with_entries(select(.key != "toolkit" and .key != "storageScaling")))
				+ {storageScaling: null}
				+ {toolkit: .spec.toolkit}
			)
		elif .kind == "PerconaServerMySQLRestore" then
			.spec.pitr = null
			| .spec.backupSource = null
		else
			.
		end
	)' <<<"${examples_json}"
}

render_csv() {
	local csv_file
	local version

	log "Rendering CSV"

	version="${CSV_VERSION:-${VERSION}}"
	csv_file="${bundle_directory}/manifests/${component_name}.v${version}.clusterserviceversion.yaml"

	export version
	export timestamp
	timestamp="$("$date" -u +"%Y-%m-%dT%H:%M:%SZ")"
	export name="${CSV_NAME_OVERRIDE:-${component_name}.v${version}}"
	export name_certified="${CSV_NAME_OVERRIDE:-${component_name}-certified.v${version}}"
	# The upgrade edges differ per bundle type, so customize_csv sets them:
	# olm.skipRange (community) or spec.skips (certified).
	export skip_range="<${version}"
	export skips
	export containerImage
	export relatedImages
	export deployment
	deployment="$(
		IMAGE="${containerImage}" yq eval '.[0].spec.template.spec.containers[0].image = env(IMAGE)' \
			operator_deployments.yaml
	)"
	export account
	account="$(yq eval '.[0] | .metadata.name' operator_accounts.yaml)"
	export clusterRules
	clusterRules="$(yq eval '[.[] | {"serviceAccountName": strenv(account), "rules": .rules}]' operator_cluster_roles.yaml)"
	export nsRules
	nsRules="$(yq eval '[.[] | {"serviceAccountName": strenv(account), "rules": .rules}]' operator_ns_roles.yaml)"
	export examples
	examples="$(build_examples)" || abort "failed to build alm-examples"
	[[ -n ${examples} ]] || abort "empty alm-examples"

	yq eval '
	  .metadata.annotations["alm-examples"] = strenv(examples) |
	  .metadata.annotations["alm-examples"] style="literal" |
	  .metadata.annotations["containerImage"] = env(containerImage) |
	  .metadata.annotations["createdAt"] = strenv(timestamp) |
	  .metadata.name = env(name) |
	  .spec.install.spec.clusterPermissions = env(clusterRules) |
	  .spec.install.spec.permissions = env(nsRules) |
	  .spec.install.spec.deployments = [( env(deployment) | .[] | { "name": .metadata.name, "spec": .spec} )] |
	  .spec.version = env(version)' bundle.csv.yaml >"${csv_file}"

	# Patch WATCH_NAMESPACE to use the OLM targetNamespaces annotation.
	yq eval --inplace '
	  (.spec.install.spec.deployments[].spec.template.spec.containers[].env[] | select(.name == "WATCH_NAMESPACE")) |=
	  {"name": "WATCH_NAMESPACE", "valueFrom": {"fieldRef": {"fieldPath": "metadata.annotations['"'"'olm.targetNamespaces'"'"']"}}}
	' "${csv_file}"

	# OpenShift feature annotations. The certified hook sets disconnected to "true".
	yq eval --inplace '
	    .metadata.annotations["features.operators.openshift.io/disconnected"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/fips-compliant"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/proxy-aware"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/tls-profiles"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/token-auth-aws"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/token-auth-azure"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/token-auth-gcp"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/cnf"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/cni"] = "false" |
	    .metadata.annotations["features.operators.openshift.io/csi"] = "false"' \
		"${csv_file}"

	customize_csv "${csv_file}"

	# Delete comments.
	sed_in_place '/^[[:space:]]*# [^#]/d' "${csv_file}"
}

normalize_bundle_permissions() {
	chmod -R a+rX "${bundle_directory}"
}

validate_bundle() {
	if [[ ${OLM_VERBOSE:-0} == "1" || ${OLM_VERBOSE:-false} == "true" ]] && command -v tree >/dev/null 2>&1; then
		tree -C "${bundle_directory}"
	fi

	run_quiet "YAML validation" \
		yamllint -d '{extends: default, rules: {line-length: disable, indentation: disable}}' "${bundle_directory}"
}

main() {
	check_tools
	load_distribution_hooks
	render_operator_manifests
	create_bundle_directory
	render_bundle_metadata
	render_bundle_dockerfile
	write_crd_manifests
	validate_manifest_inputs
	prepare_distribution
	render_csv
	normalize_bundle_permissions
	validate_bundle
}

main "$@"
