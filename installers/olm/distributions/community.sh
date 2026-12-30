#!/usr/bin/env bash
# shellcheck disable=SC2154  # sed, log, component_name, relatedImages, ... come from generate.sh
set -euo pipefail

# Community bundles use the images of e2e-tests/release_versions, with the
# MySQL, router and backup images of the deploy/cr.yaml release line.

set_release_image_ref() {
	local variable="$1"
	local key="$2"
	local image

	image="$(release_version_value "${key}")" || return

	printf -v "${variable}" '%s' "$(qualified_image "${image}")"
}

build_distribution_data() {
	local operator mysql router backup haproxy orchestrator pmm toolkit logcollector binlog_server
	local pillar
	local image_ref

	pillar="$(mysql_pillar | tr -d '.')"
	[[ -n ${pillar} ]] || abort "unable to read the MySQL release line from deploy/cr.yaml"

	for image_ref in \
		"operator IMAGE_OPERATOR" \
		"mysql IMAGE_MYSQL${pillar}" \
		"router IMAGE_ROUTER${pillar}" \
		"backup IMAGE_BACKUP${pillar}" \
		"haproxy IMAGE_HAPROXY" \
		"orchestrator IMAGE_ORCHESTRATOR" \
		"pmm IMAGE_PMM_CLIENT" \
		"toolkit IMAGE_TOOLKIT" \
		"logcollector IMAGE_LOG_COLLECTOR" \
		"binlog_server IMAGE_BINLOG_SERVER"; do
		# shellcheck disable=SC2086  # word splitting intended: "<variable> <key>"
		set_release_image_ref ${image_ref} || return
	done

	jq -nc \
		--arg operator "${operator}" \
		--arg mysql "${mysql}" \
		--arg router "${router}" \
		--arg backup "${backup}" \
		--arg haproxy "${haproxy}" \
		--arg orchestrator "${orchestrator}" \
		--arg pmm "${pmm}" \
		--arg toolkit "${toolkit}" \
		--arg logcollector "${logcollector}" \
		--arg binlog_server "${binlog_server}" \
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
			}
		}'
}

distribution_package_name() {
	echo -n "${component_name}"
}

# Community catalogs build the upgrade graph in semver mode: olm.skipRange only
# adds a shortcut from every older version and never drops a bundle.
customize_csv() {
	yq eval --inplace \
		'.metadata.annotations["olm.skipRange"] = env(skip_range)' \
		"$1"
}
