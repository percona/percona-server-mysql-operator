#!/bin/bash

set -e

log() {
	local level=$1
	local message=$2
	local date=$(/usr/bin/date +"%d/%b/%Y:%H:%M:%S.%3N")

	echo "{\"time\":\"${date}\", \"level\": \"${level}\", \"message\": \"${message}\"}"
}

MYSQL_SERVER_IP=$3
MYSQL_SERVER_PORT='33062'

MONITOR_USER='monitor'
MONITOR_PASSWORD=$(/bin/cat /etc/mysql/mysql-users-secret/monitor)

TIMEOUT=${HA_CONNECTION_TIMEOUT:-10}
# covers the server greeting too, which is slow on a loaded server;
# keep it below the check budget (inter in haproxy-entrypoint.sh)
CONNECT_TIMEOUT=${HA_CHECK_CONNECT_TIMEOUT:-4}
MYSQL_CMDLINE="/usr/bin/timeout $TIMEOUT /usr/bin/mysql -BnN --connect-timeout=${CONNECT_TIMEOUT} -u${MONITOR_USER} -h ${MYSQL_SERVER_IP} -P ${MYSQL_SERVER_PORT}"

CLUSTER_TYPE=${CLUSTER_TYPE:-$(/bin/cat /tmp/cluster_type)}
IS_CLUSTERSET_REPLICA="$(/bin/cat /etc/haproxy/internal-config/is_clusterset_replica 2>/dev/null || echo 0)"

# prints the other servers that are UP in this backend; 'UP 1/2' (already failing) doesn't count
other_up_servers() {
	echo "show stat" \
		| /usr/bin/timeout 1 /usr/bin/socat stdio /etc/haproxy/mysql/haproxy.sock \
		| /usr/bin/awk -F, -v b="${HAPROXY_PROXY_NAME}" -v s="${HAPROXY_SERVER_NAME}" \
			'$1 == b && $2 != s && $2 != "BACKEND" && $18 == "UP" { print $2 }'
}

# two servers can look like a primary, e.g. an old one cut off from orchestrator. keep the one
# behind the primary service, or the lowest ordinal if the service can't tell
wins_tie() {
	local others
	others=$(other_up_servers) || return 0
	if [[ -z ${others} ]]; then
		return 0
	fi

	local primary_service="${HAPROXY_SERVER_NAME%-mysql-*}-mysql-primary"
	local elected='' elected_ro=''
	read -r elected elected_ro < <(MYSQL_PWD="${MONITOR_PASSWORD}" /usr/bin/timeout 1 /usr/bin/mysql -BnN -u"${MONITOR_USER}" \
		-h "${primary_service}" -P "${MYSQL_SERVER_PORT}" -e 'select @@hostname, @@global.read_only' 2>/dev/null) || true

	log WARNING "${HAPROXY_SERVER_NAME} and ${others//$'\n'/,} both look like a primary, elected: ${elected:-unknown}"

	if [[ ${elected} == "${HAPROXY_SERVER_NAME}" ]]; then
		return 0
	elif [[ -n ${elected} ]] && /bin/grep -qxF "${elected}" <<<"${others}"; then
		# read-only: it was just demoted and haproxy hasn't noticed yet
		[[ ${elected_ro} == '1' ]]
	else
		[[ $(printf '%s\n' "${HAPROXY_SERVER_NAME}" "${others}" | /usr/bin/sort -V | /usr/bin/head -n1) == "${HAPROXY_SERVER_NAME}" ]]
	fi
}

exit_ok() {
	if ! wins_tie; then
		log WARNING "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK: another server is the primary"
		exit 1
	fi
	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is OK"
	exit 0
}

check_async() {
	local VALUES=$(MYSQL_PWD="${MONITOR_PASSWORD}" ${MYSQL_CMDLINE} -e "select concat(concat(@@global.read_only,',', @@global.super_read_only));select service_state from performance_schema.replication_connection_status where channel_name='';select service_state from performance_schema.replication_applier_status where channel_name='';")

	# shellcheck disable=SC2207
	local REPLICATION_STATUS=($(echo "$VALUES" | /bin/tr "," "\n"))
	local READ_ONLY=${REPLICATION_STATUS[0]}
	local SUPER_RO=${REPLICATION_STATUS[1]}
	local REP_IO_STATUS=${REPLICATION_STATUS[2]}
	local REP_SQL_STATUS=${REPLICATION_STATUS[3]}

	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} Super_Read_Only: ${SUPER_RO} Read_Only: ${READ_ONLY} Replica_IO_Running: ${REP_IO_STATUS} Replica_SQL_Running: ${REP_SQL_STATUS}"

	if [[ ${SUPER_RO} == '0' ]] && [[ ${READ_ONLY} == '0' ]] && [[ ${REP_IO_STATUS} != 'ON' ]] && [[ ${REP_SQL_STATUS} != 'ON' ]]; then
		exit_ok
	else
		log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK"
		exit 1
	fi
}

check_gr() {
	local VALUES=$(MYSQL_PWD="${MONITOR_PASSWORD}" ${MYSQL_CMDLINE} -e "select concat(@@global.read_only,',',@@global.super_read_only,',',m.MEMBER_STATE,',',m.MEMBER_ROLE,',',ifnull(s.COUNT_TRANSACTIONS_REMOTE_IN_APPLIER_QUEUE,0)) from performance_schema.replication_group_members m left join performance_schema.replication_group_member_stats s using (MEMBER_ID) where m.MEMBER_ID = @@global.server_uuid;")

	# shellcheck disable=SC2207
	local REPLICATION_STATUS=($(echo "$VALUES" | /bin/tr "," "\n"))
	local READ_ONLY=${REPLICATION_STATUS[0]}
	local SUPER_RO=${REPLICATION_STATUS[1]}
	local NODE_STATUS=${REPLICATION_STATUS[2]}
	local MEMBER_ROLE=${REPLICATION_STATUS[3]}
	local APPLIER_QUEUE=${REPLICATION_STATUS[4]}

	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} Super_Read_Only: ${SUPER_RO} Read_Only: ${READ_ONLY} Node_Status: ${NODE_STATUS} Member_Role: ${MEMBER_ROLE} Applier_Queue: ${APPLIER_QUEUE} Is_Clusterset_Replica: ${IS_CLUSTERSET_REPLICA}"

	if [[ ${IS_CLUSTERSET_REPLICA} == '1' ]] && [[ ${MEMBER_ROLE} == 'PRIMARY' ]] && [[ ${NODE_STATUS} == "ONLINE" ]] && [[ ${SUPER_RO} == '1' ]] && [[ ${READ_ONLY} == '1' ]]; then
		exit_ok
	elif [[ ${MEMBER_ROLE} == 'PRIMARY' ]] && [[ ${SUPER_RO} == '0' ]] && [[ ${READ_ONLY} == '0' ]] && [[ ${NODE_STATUS} == "ONLINE" ]]; then
		exit_ok
	elif [[ ${IS_CLUSTERSET_REPLICA} != '1' ]] && [[ ${MEMBER_ROLE} == 'PRIMARY' ]] && [[ ${NODE_STATUS} == "ONLINE" ]] && [[ ${READ_ONLY} == '1' ]]; then
		log WARNING "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} is PRIMARY but not writable yet: ${APPLIER_QUEUE} transactions in applier queue"
		log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK"
		exit 1
	else
		log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK"
		exit 1
	fi
}

if [[ ${CLUSTER_TYPE} == "async" ]]; then
	check_async
elif [[ ${CLUSTER_TYPE} == "group-replication" ]]; then
	check_gr
else
	log ERROR "Invalid cluster type: ${CLUSTER_TYPE}"
	exit 1
fi
