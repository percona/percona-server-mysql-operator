#!/usr/bin/env bash
# shellcheck disable=SC2154  # sed, log, component_name, relatedImages, ... come from generate.sh
set -euo pipefail

# Certified bundles resolve their images through the Red Hat catalog.
redhat_release="${CSV_VERSION:-${VERSION}}"
# The first version in the certified catalog; v0.x tech-preview tags are older.
redhat_skips_min_version="${REDHAT_SKIPS_MIN_VERSION:-1.0.0}"
redhat_registry="${REDHAT_REGISTRY:-registry.connect.redhat.com}"
redhat_catalog_api="${REDHAT_CATALOG_API:-https://catalog.redhat.com/api/containers/v1}"
redhat_catalog_curl_timeout="${REDHAT_CATALOG_CURL_TIMEOUT:-20}"
redhat_operator_repository="${REDHAT_OPERATOR_REPOSITORY:-percona/percona-server-mysql-operator}"
redhat_containers_repository="${REDHAT_CONTAINERS_REPOSITORY:-percona/percona-server-mysql-operator-containers}"
redhat_operator_tag="${REDHAT_OPERATOR_TAG:-${redhat_release}}"
redhat_related_images="[]"
redhat_missing_digests=()

image_tag() {
	local image="$1"

	echo -n "${image##*:}"
}

digest_key() {
	echo -n "$1" \
		| "$sed" -E 's/[^[:alnum:]]+/_/g' \
		| tr '[:lower:]' '[:upper:]'
}

catalog_digest() {
	local repository="$1"
	local tag="$2"
	local digest

	debug "Resolving Red Hat digest for ${redhat_registry}/${repository}:${tag}"

	digest="$(
		curl -fsSL \
			--connect-timeout 5 \
			--max-time "${redhat_catalog_curl_timeout}" \
			"${redhat_catalog_api}/repositories/registry/${redhat_registry}/repository/${repository}/tag/${tag}" \
			2>/dev/null \
			| jq -er '.docker_image_digest // .data.docker_image_digest // .data[0].docker_image_digest' 2>/dev/null
	)" || digest="$(
		curl -fsSL \
			--connect-timeout 5 \
			--max-time "${redhat_catalog_curl_timeout}" \
			"${redhat_catalog_api}/repositories/registry/${redhat_registry}/repository/${repository}/images?page_size=500" \
			2>/dev/null \
			| jq -er \
				--arg tag "${tag}" \
				'first(.data[] | select(any(.repositories[]?.tags[]?; .name == $tag)) | .docker_image_digest)' \
				2>/dev/null
	)" || digest=""

	if [[ -n ${digest} && ${digest} != "null" ]]; then
		echo -n "sha256:${digest#sha256:}"
		return
	fi

	return 1
}

# Prints the image reference for one related image. REDHAT_IMAGE_DIGEST_<NAME>
# (for example REDHAT_IMAGE_DIGEST_OPERATOR or REDHAT_IMAGE_DIGEST_MYSQL8_4)
# pins a digest instead of resolving it.
set_image_ref() {
	local key="$1"
	local name="$2"
	local repository="$3"
	local tag="$4"
	local digest_var
	local digest
	local dev_image

	digest_var="REDHAT_IMAGE_DIGEST_$(digest_key "${name}")"
	digest="${!digest_var:-}"

	if [[ -z ${digest} ]]; then
		digest="$(catalog_digest "${repository}" "${tag}")" || digest=""
	fi

	# A development bundle of an unreleased version has no certified images yet:
	# use the development image of e2e-tests/release_versions, as community does.
	# require_release_image has checked that the key is set.
	if [[ -z ${digest} && ${BUNDLE_DEV_IMAGES:-0} == "1" ]]; then
		dev_image="${!key}"
		log "No Red Hat digest for ${repository}:${tag}; using the development image ${dev_image}"
		qualified_image "${dev_image}"
		return
	fi

	if [[ -z ${digest} ]]; then
		if [[ ${BUNDLE_SKIP_DIGEST_FAILURE:-0} != "1" ]]; then
			abort "unable to resolve digest for ${redhat_registry}/${repository}:${tag}; set BUNDLE_SKIP_DIGEST_FAILURE=1 to continue with <DIGEST>"
		fi

		digest="<DIGEST>"
	fi

	if [[ ${digest} != "<DIGEST>" ]]; then
		digest="sha256:${digest#sha256:}"
	fi

	echo -n "${redhat_registry}/${repository}@${digest}"
}

validate_certified_tag() {
	local key="$1"
	local tag="$2"
	local source_tag="${3:-}"
	local expected=""

	case "${key}" in
		IMAGE_OPERATOR)
			expected="${redhat_operator_tag}"
			;;
		IMAGE_MYSQL[0-9]*)
			expected="${redhat_release}-ps-${source_tag}"
			;;
		IMAGE_ROUTER[0-9]*)
			expected="${redhat_release}-router-${source_tag}"
			;;
		IMAGE_BACKUP[0-9]*)
			expected="${redhat_release}-backup-${source_tag}"
			;;
		IMAGE_LOG_COLLECTOR)
			expected="${redhat_release}-logcollector-${source_tag}"
			;;
		IMAGE_TOOLKIT)
			expected="${redhat_release}-toolkit"
			;;
		IMAGE_PMM_CLIENT)
			expected="${redhat_release}-pmm3"
			;;
		IMAGE_HAPROXY)
			expected="${redhat_release}-haproxy"
			;;
		IMAGE_ORCHESTRATOR)
			expected="${redhat_release}-orchestrator"
			;;
		IMAGE_BINLOG_SERVER)
			expected="${redhat_release}-binlog-server"
			;;
		*)
			abort "unsupported certified image key: ${key}"
			;;
	esac

	[[ ${tag} == "${expected}" ]] \
		|| abort "invalid Red Hat tag for ${key}: got '${tag}', expected '${expected}'"
}

add_related_image() {
	local key="$1"
	local name="$2"
	local repository="$3"
	local tag="$4"
	local source_tag="${5:-}"
	local image

	validate_certified_tag "${key}" "${tag}" "${source_tag}"

	# set_image_ref runs in a subshell: its abort only ends that subshell, and
	# it cannot update redhat_missing_digests. Both are handled here.
	image="$(set_image_ref "${key}" "${name}" "${repository}" "${tag}")" || exit $?
	[[ -n ${image} ]] || abort "empty image reference for ${name}"
	if [[ ${image} == *"@<DIGEST>" ]]; then
		redhat_missing_digests+=("${name}:${redhat_registry}/${repository}:${tag}")
	fi

	log "Related image ${name}: ${image}"

	redhat_related_images="$(
		jq -c \
			--arg name "${name}" \
			--arg image "${image}" \
			'. + [{ name: $name, image: $image }]' \
			<<<"${redhat_related_images}"
	)"
}

# The MySQL release lines of release_versions, newest first: one line (for
# example 9.7) per IMAGE_MYSQL<digits> key, read from the image tag.
mysql_lines() {
	local key
	local line

	for key in $(compgen -v IMAGE_MYSQL); do
		[[ ${key} =~ ^IMAGE_MYSQL[0-9]+$ ]] || continue
		line="$(grep -oE '[0-9]+\.[0-9]+' <<<"$(image_tag "${!key}")" | head -1)"
		[[ -n ${line} && "IMAGE_MYSQL${line//./}" == "${key}" ]] \
			|| abort "unable to read the MySQL release line of ${key}=${!key}"
		echo "${line}"
	done | sort -t. -k1,1nr -k2,2nr
}

# A component with one image per MySQL release line: ps, router or backup.
add_versioned_related_image() {
	local component="$1"
	local key_prefix="$2"
	local name_prefix="$3"
	local line
	local key
	local tag

	for line in ${mysql_lines}; do
		key="${key_prefix}${line//./}"
		tag="$(image_tag "${!key}")"
		add_related_image "${key}" "${name_prefix}${line}" "${redhat_containers_repository}" \
			"${redhat_release}-${component}-${tag}" "${tag}"
	done
}

related_image_by_name() {
	local name="$1"

	jq --raw-output \
		--arg name "${name}" \
		'map(select(.name == $name)) | last.image // ""' \
		<<<"${redhat_related_images}"
}

require_release_image() {
	local key="$1"

	if [[ -z ${!key:-} ]]; then
		abort "${key} is required in ${release_versions_file}"
	fi
}

report_missing_digests() {
	local item

	[[ ${#redhat_missing_digests[@]} -eq 0 ]] && return

	log "Digest resolution failed for the following image(s); <DIGEST> was used because BUNDLE_SKIP_DIGEST_FAILURE is enabled:"
	for item in "${redhat_missing_digests[@]}"; do
		log "  - ${item}"
	done
}

build_redhat_related_images() {
	local key
	local line
	local mysql_lines
	local logcollector_tag
	local pillar

	log "Building Red Hat related images from ${release_versions_file}"

	[[ -f ${release_versions_file} ]] \
		|| abort "release versions file not found: ${release_versions_file}"

	# shellcheck source=/dev/null
	source "${release_versions_file}"

	mysql_lines="$(mysql_lines)" || exit 1
	[[ -n ${mysql_lines} ]] || abort "no IMAGE_MYSQL<line> keys in ${release_versions_file}"

	for key in \
		IMAGE_OPERATOR \
		$(for line in ${mysql_lines}; do echo "IMAGE_MYSQL${line//./} IMAGE_ROUTER${line//./} IMAGE_BACKUP${line//./}"; done) \
		IMAGE_HAPROXY \
		IMAGE_ORCHESTRATOR \
		IMAGE_TOOLKIT \
		IMAGE_LOG_COLLECTOR \
		IMAGE_BINLOG_SERVER \
		IMAGE_PMM_CLIENT; do
		require_release_image "${key}"
	done

	logcollector_tag="$(image_tag "${IMAGE_LOG_COLLECTOR}")"

	add_versioned_related_image ps IMAGE_MYSQL mysql
	add_versioned_related_image router IMAGE_ROUTER router
	add_versioned_related_image backup IMAGE_BACKUP backup
	add_related_image IMAGE_LOG_COLLECTOR logcollector "${redhat_containers_repository}" \
		"${redhat_release}-logcollector-${logcollector_tag}" "${logcollector_tag}"
	add_related_image IMAGE_TOOLKIT toolkit "${redhat_containers_repository}" "${redhat_release}-toolkit"
	add_related_image IMAGE_PMM_CLIENT pmm3 "${redhat_containers_repository}" "${redhat_release}-pmm3"
	add_related_image IMAGE_HAPROXY haproxy "${redhat_containers_repository}" "${redhat_release}-haproxy"
	add_related_image IMAGE_ORCHESTRATOR orchestrator "${redhat_containers_repository}" "${redhat_release}-orchestrator"
	add_related_image IMAGE_BINLOG_SERVER binlog-server "${redhat_containers_repository}" "${redhat_release}-binlog-server"
	add_related_image IMAGE_OPERATOR operator "${redhat_operator_repository}" "${redhat_operator_tag}"

	report_missing_digests

	pillar="$(mysql_pillar)"
	[[ -n ${pillar} ]] || abort "unable to read the MySQL release line from deploy/cr.yaml"

	jq -nc \
		--arg operator "$(related_image_by_name operator)" \
		--arg mysql "$(related_image_by_name "mysql${pillar}")" \
		--arg router "$(related_image_by_name "router${pillar}")" \
		--arg backup "$(related_image_by_name "backup${pillar}")" \
		--arg haproxy "$(related_image_by_name haproxy)" \
		--arg orchestrator "$(related_image_by_name orchestrator)" \
		--arg pmm "$(related_image_by_name pmm3)" \
		--arg toolkit "$(related_image_by_name toolkit)" \
		--arg logcollector "$(related_image_by_name logcollector)" \
		--arg binlog_server "$(related_image_by_name binlog-server)" \
		--argjson related_images "${redhat_related_images}" \
		'{
			images: {
				operator: $operator,
				mysql: $mysql,
				router: $router,
				backup: $backup,
				haproxy: $haproxy,
				orchestrator: $orchestrator,
				pmm: $pmm,
				toolkit: $toolkit,
				logcollector: $logcollector,
				binlogServer: $binlog_server
			},
			relatedImages: $related_images,
			initContainer: true
		}'
}

# The certified catalog builds the upgrade graph in replaces mode: only the
# bundles named in replaces or spec.skips stay in the channel. olm.skipRange
# without replaces drops every older bundle, so certified bundles list every older
# version in spec.skips: each vX.Y.Z git tag from REDHAT_SKIPS_MIN_VERSION up
# to, but not including, the bundle version.
build_redhat_skips() {
	local min_version="v${redhat_skips_min_version#v}"
	local current_version="v${redhat_release#v}"
	local skips

	log "Building Red Hat skips from ${min_version} up to ${current_version}"

	skips="$(
		git -C "${repo_root}" tag --list 'v*' \
			| jq -Rsc \
				--arg min_version "${min_version}" \
				--arg current_version "${current_version}" \
				--arg package_name "${component_name}-certified" \
				'
				def version_parts: ltrimstr("v") | split(".") | map(tonumber);

				($min_version | version_parts) as $min
				| ($current_version | version_parts) as $current
				| split("\n")
				| map(select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")))
				| map({tag: ., version: version_parts})
				| map(select(.version >= $min and .version < $current))
				| sort_by(.version)
				| map($package_name + "." + .tag)
				'
	)" || abort "unable to build spec.skips from the git tags of ${repo_root}"

	# Only the first certified version has nothing to skip. An empty list for
	# a later one means the tags are missing (shallow clone): fetch them.
	if [[ ${skips} == "[]" && ${current_version} != "${min_version}" ]]; then
		abort "no release tags from ${min_version} below ${current_version} in ${repo_root}; run 'git fetch --tags' or set REDHAT_SKIPS_MIN_VERSION"
	fi

	echo -n "${skips}"
}

distribution_package_name() {
	echo -n "${component_name}-certified"
}

customize_csv() {
	# Rendered as block YAML so each related image (and skipped version) sits
	# on its own lines.
	local related_images_yaml
	local skips_yaml
	related_images_yaml="$(yq -P -p=json -o=yaml '.' <<<"${relatedImages}")"
	skips_yaml="$(yq -P -p=json -o=yaml '.' <<<"${skips}")"
	export related_images_yaml
	export skips_yaml

	yq eval --inplace '
		.spec.relatedImages = env(related_images_yaml) |
		.spec.skips = env(skips_yaml) |
		del(.metadata.annotations["olm.skipRange"]) |
		.metadata.annotations.certified = "true" |
		.metadata.annotations["features.operators.openshift.io/disconnected"] = "true" |
		.metadata.name = strenv(name_certified)
	' "$1"
}

build_distribution_data() {
	local redhat_data
	local skips

	redhat_data="$(build_redhat_related_images)" || return

	jq -e \
		'.images.operator and (.relatedImages | type == "array")' \
		>/dev/null \
		<<<"${redhat_data}" \
		|| abort "Invalid Red Hat image data"

	skips="$(build_redhat_skips)" || exit $?

	jq -c --argjson skips "${skips}" '. + {skips: $skips}' <<<"${redhat_data}"
}
