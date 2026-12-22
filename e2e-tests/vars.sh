#!/bin/bash

export ROOT_REPO=${ROOT_REPO:-${PWD}}
export DEPLOY_DIR="${DEPLOY_DIR:-${ROOT_REPO}/deploy}"
export TESTS_DIR="${TESTS_DIR:-${ROOT_REPO}/e2e-tests}"
export TESTS_CONFIG_DIR="${TESTS_CONFIG_DIR:-${TESTS_DIR}/conf}"
export TEST_CONFIG_DIR="${TEST_CONFIG_DIR:-${TESTS_DIR}/tests/${test_name}/conf}"
export TEMP_DIR="/tmp/kuttl/ps/${test_name}"

export GIT_BRANCH=$(git rev-parse --abbrev-ref HEAD)
export VERSION=${VERSION:-$(echo "${GIT_BRANCH}" | sed -e 's^/^-^g; s^[.]^-^g;' | tr '[:upper:]' '[:lower:]')}

export PMM_SERVER_VERSION=${PMM_SERVER_VERSION:-"1.4.3"}
export CERT_MANAGER_VER="1.21.2"
export SEAWEEDFS_VER="4.47.0"
export CHAOS_MESH_VER="2.7.2"
export VAULT_VER="0.16.1"

if [[ -z ${MYSQL_VERSION-} && -n ${IMAGE_MYSQL-} ]]; then
	export MYSQL_VERSION=$(echo "$IMAGE_MYSQL" | sed -E 's/.*://; s/^[^0-9]*([0-9]+\.[0-9]+).*/\1/')
fi

export MYSQL_VERSION=${MYSQL_VERSION:-"9.7"}

export date=$(which gdate || which date)
export sed=$(which gsed || which sed)

oc get projects &>/dev/null && export OPENSHIFT=4 || :
if kubectl get nodes | grep "^minikube" >/dev/null; then
	export MINIKUBE=1
fi

image_with_registry() {
	local image="$1"
	local registry="${IMAGE_REGISTRY:-docker.io}"

	case "$image" in
		percona/* | perconalab/*)
			echo "${registry%/}/${image}"
			;;
		*)
			echo "$image"
			;;
	esac
}

set_image() {
	local image_var="$1"
	local default_image="$2"
	local image="${!image_var:-$default_image}"

	export "${image_var}=$(image_with_registry "$image")"
}

set_image IMAGE "perconalab/percona-server-mysql-operator:${VERSION}"
# We will not build custom images for 9.7 and will use pillar latest ones (main version tag)
if [[ ${MYSQL_VERSION} == "9.7" ]]; then
	set_image IMAGE_MYSQL "percona/percona-server:${MYSQL_VERSION}"
	set_image IMAGE_BACKUP "percona/percona-xtrabackup:${MYSQL_VERSION}"
	set_image IMAGE_ROUTER "percona/percona-mysql-router:${MYSQL_VERSION}"
else
	set_image IMAGE_MYSQL "perconalab/percona-server-mysql-operator:main-psmysql${MYSQL_VERSION}"
	set_image IMAGE_BACKUP "perconalab/percona-server-mysql-operator:main-backup${MYSQL_VERSION}"
	set_image IMAGE_ROUTER "perconalab/percona-server-mysql-operator:main-router${MYSQL_VERSION}"
fi
set_image IMAGE_ORCHESTRATOR "perconalab/percona-server-mysql-operator:main-orchestrator"
set_image IMAGE_TOOLKIT "perconalab/percona-server-mysql-operator:main-toolkit"
set_image IMAGE_HAPROXY "perconalab/percona-server-mysql-operator:main-haproxy"
set_image IMAGE_BINLOG_SERVER "perconalab/percona-binlog-server:latest"
set_image IMAGE_LOG_COLLECTOR "perconalab/fluentbit:main-logcollector"
set_image IMAGE_PMM_CLIENT "perconalab/pmm-client:3-dev-latest"
set_image IMAGE_PMM_SERVER "perconalab/pmm-server:3-dev-latest"

# autoConfig.version must be <major>.<minor>.<patch>. Release images carry it in
# the tag (percona-server:8.4.11-11.1 -> 8.4.11). Main images do not, so fall back
# to <major>.<minor>.0, or 8.0.46 for 8.0: the autoconfig calculator supports
# 8.0.46 and later only and falls back to autotune for older versions.
autoconfig_version() {
	local tag="${IMAGE_MYSQL##*:}"

	if [[ $IMAGE_MYSQL == *:* && $tag =~ ^([0-9]+\.[0-9]+\.[0-9]+) ]]; then
		echo "${BASH_REMATCH[1]}"
	elif [[ ${MYSQL_VERSION} == "8.0" ]]; then
		echo "8.0.46"
	else
		echo "${MYSQL_VERSION}.0"
	fi
}

export MYSQL_AUTOCONFIG_VERSION=${MYSQL_AUTOCONFIG_VERSION:-$(autoconfig_version)}
