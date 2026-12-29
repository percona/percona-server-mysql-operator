#!/usr/bin/env bash

# shellcheck source=cmd/example-gen/scripts/lib/util.sh
. "$SCRIPT_DIR/lib/util.sh"

export RESOURCE_PATH="deploy/backup/backup.yaml"

sort_yaml() {
	SPEC_ORDER='"clusterName", "storageName", "type", "incrementalBaseBackupName", "sourcePod", "sourceRole", "containerOptions", "startingDeadlineSeconds", "suspendedDeadlineSeconds"'
	CONTAINER_OPTS_ORDER='"env", "args"'

	yq - \
		| yq '.spec |= pick((['"$SPEC_ORDER"'] + keys) | unique)' \
		| yq '.spec.containerOptions |= pick((['"$CONTAINER_OPTS_ORDER"'] + keys) | unique)'
}

remove_fields() {
	yq - \
		| yq "del(.status)"
}

del_fields_to_comment() {
	yq - \
		| yq "del(.spec.containerOptions)" \
		| yq "del(.spec.sourcePod)" \
		| yq "del(.spec.sourceRole)" \
		| yq "del(.spec.incrementalBaseBackupName)" \
		| yq "del(.spec.type)" \
		| yq "del(.spec.startingDeadlineSeconds)" \
		| yq "del(.spec.suspendedDeadlineSeconds)"
}
