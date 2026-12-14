#!/bin/bash

set -e

SIDECAR_PORT="6450"
SIDECAR_USER="xtrabackup"
SIDECAR_PASS_FILE="/etc/mysql/mysql-users-secret/${SIDECAR_USER}"

log() {
	echo "$(date -u +'%Y-%m-%dT%H:%M:%SZ') $*"
}

request_data() {
	case "${STORAGE_TYPE}" in
		"s3")
			cat <<-EOF
				{
				    "destination": "$(json_escape "${BACKUP_DEST}")",
				    "type": "$(json_escape "${STORAGE_TYPE}")",
				    "caCert": "$(json_escape "${SSL_CERT_FILE:-}")",
				    "containerOptions": ${CONTAINER_OPTIONS},
				    "verifyTLS": $(json_escape "${VERIFY_TLS}"),
					"incrementalLsn": "$(json_escape "${INCREMENTAL_LSN}")",
					"encryptionKeyFile": "$(json_escape "${ENCRYPTION_KEY_FILE}")",
					"encryptionKeyVersion": "$(json_escape "${ENCRYPTION_KEY_FILE_VERSION}")",
				    "s3": {
				        "bucket": "$(json_escape "${S3_BUCKET}")",
				        "endpointUrl": "$(json_escape "${AWS_ENDPOINT}")",
				        "accessKey": "$(json_escape "${AWS_ACCESS_KEY_ID}")",
				        "secretKey": "$(json_escape "${AWS_SECRET_ACCESS_KEY}")",
				        "region": "$(json_escape "${AWS_DEFAULT_REGION}")"
				    }
				}
			EOF
			;;
		"gcs")
			cat <<-EOF
				{
				    "destination": "$(json_escape "${BACKUP_DEST}")",
				    "verifyTLS": $(json_escape "${VERIFY_TLS}"),
				    "type": "$(json_escape "${STORAGE_TYPE}")",
				    "containerOptions": ${CONTAINER_OPTIONS},
					"incrementalLsn": "$(json_escape "${INCREMENTAL_LSN}")",
					"encryptionKeyFile": "$(json_escape "${ENCRYPTION_KEY_FILE}")",
					"encryptionKeyVersion": "$(json_escape "${ENCRYPTION_KEY_FILE_VERSION}")",
				    "gcs": {
				        "bucket": "$(json_escape "${GCS_BUCKET}")",
				        "endpointUrl": "$(json_escape "${GCS_ENDPOINT}")",
				        "accessKey": "$(json_escape "${ACCESS_KEY_ID}")",
				        "secretKey": "$(json_escape "${SECRET_ACCESS_KEY}")",
				        "storageClass": "$(json_escape "${GCS_STORAGE_CLASS}")"
				    }
				}
			EOF
			;;
		"azure")
			cat <<-EOF
				{
				    "destination": "$(json_escape "${BACKUP_DEST}")",
				    "verifyTLS": $(json_escape "${VERIFY_TLS}"),
				    "type": "$(json_escape "${STORAGE_TYPE}")",
				    "containerOptions": ${CONTAINER_OPTIONS},
					"incrementalLsn": "$(json_escape "${INCREMENTAL_LSN}")",
					"encryptionKeyFile": "$(json_escape "${ENCRYPTION_KEY_FILE}")",
					"encryptionKeyVersion": "$(json_escape "${ENCRYPTION_KEY_FILE_VERSION}")",
				    "azure": {
				        "containerName": "$(json_escape "${AZURE_CONTAINER_NAME}")",
				        "storageAccount": "$(json_escape "${AZURE_STORAGE_ACCOUNT}")",
				        "accessKey": "$(json_escape "${AZURE_ACCESS_KEY}")",
				        "endpointUrl": "$(json_escape "${AZURE_ENDPOINT}")",
				        "storageClass": "$(json_escape "${AZURE_STORAGE_CLASS}")"
				    }
				}
			EOF
			;;
	esac
}

sidecar_curl() {
	printf 'user = "%s:%s"\n' "${SIDECAR_USER}" "$(json_escape "$(<"${SIDECAR_PASS_FILE}")")" | curl -K - "$@"
}

# json_escape takes a string and replaces `\` to `\\` and `"` to `\"` to make it safe to insert provided argument into a json string
json_escape() {
	escaped_backslash=${1//\\/\\\\}
	escaped_quotes=${escaped_backslash//\"/\\\"}
	echo -n "$escaped_quotes"
}

request_backup() {
	local sleep_duration=$1
	local auth_retries=${2:-5}
	local http_code

	log "Trying to run backup ${BACKUP_NAME} on ${SRC_NODE}"
	http_code=$(
		sidecar_curl -s -o /dev/null \
			-d "$(request_data)" \
			-H "Content-Type: application/json" \
			-w "httpcode=%{http_code}" \
			"http://${SRC_NODE}:${SIDECAR_PORT}/backup/${BACKUP_NAME}" \
			| sed -e 's/.*\httpcode=//'
	)
	if [ "${http_code}" -eq 200 ]; then
		return
	fi
	if [ "${http_code}" -eq 409 ]; then
		log "Backup is already running on ${SRC_NODE}"
	elif [ "${http_code}" -eq 401 ] && [ "${auth_retries}" -gt 0 ]; then
		log "Sidecar on ${SRC_NODE} rejected the credentials"
		auth_retries=$((auth_retries - 1))
	else
		log "Backup ${BACKUP_NAME} failed. Check logs to troubleshoot:"
		log "kubectl logs ${SRC_NODE%%.*} xtrabackup"
		exit 1
	fi

	log "Trying again after ${sleep_duration} seconds"
	sleep "${sleep_duration}"
	if [ "${sleep_duration}" -lt 600 ]; then
		sleep_duration=$((sleep_duration * 2))
	fi
	request_backup "${sleep_duration}" "${auth_retries}"
}

request_logs() {
	sidecar_curl -sf http://"${SRC_NODE}":${SIDECAR_PORT}/logs/"${BACKUP_NAME}"
}

main() {
	if [ ! -r "${SIDECAR_PASS_FILE}" ]; then
		log "ERROR: ${SIDECAR_PASS_FILE} is missing, cannot authenticate to the sidecar"
		exit 1
	fi
	request_backup 10
	request_logs || log "WARNING: Could not get logs from source node ${SRC_NODE}"

	log "Backup finished and uploaded successfully to ${BACKUP_DEST}"
}

main
