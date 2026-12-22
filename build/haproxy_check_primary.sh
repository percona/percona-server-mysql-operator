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

# two servers can look like a primary, e.g. an old one cut off from orchestrator. this one loses
# if the internal primary service points to another server, unless that one is gone or says it
# isn't the primary: after a failover the service can be behind by a few seconds
wins_election() {
	local elected
	elected=$(/usr/bin/timeout 1 /usr/bin/getent ahosts "${HAPROXY_SERVER_NAME%-mysql-*}-primary-internal" | /usr/bin/awk '{ print $1 }' | /usr/bin/sort -u)
	if [[ -z ${elected} ]] || /bin/grep -qxF "${MYSQL_SERVER_IP}" <<<"${elected}"; then
		return 0
	fi
	elected=${elected%%$'\n'*}

	local query='select @@global.read_only = 0'
	if [[ ${CLUSTER_TYPE} == "group-replication" ]]; then
		# not read_only, the primary of a clusterset replica has it on
		query="select count(*) from performance_schema.replication_group_members where MEMBER_ID = @@global.server_uuid and MEMBER_STATE = 'ONLINE' and MEMBER_ROLE = 'PRIMARY'"
	fi

	local out
	out=$(MYSQL_PWD="${MONITOR_PASSWORD}" /usr/bin/timeout 2 /usr/bin/mysql -BnN --connect-timeout=1 -u"${MONITOR_USER}" \
		-h "${elected}" -P "${MYSQL_SERVER_PORT}" -e "${query}" 2>&1) || true

	log WARNING "${HAPROXY_SERVER_NAME} looks like a primary but ${elected} is elected, which answered: ${out//[$'\n\"']/ }"

	# 2003: can't connect. any other error is a server that is up but slow
	/bin/grep -qx 0 <<<"${out}" || [[ ${out} == *'ERROR 2003 '* ]]
}

exit_ok() {
	if ! wins_election; then
		log WARNING "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK: another server is the primary"
		exit 1
	fi
	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is OK"
	exit 0
}

# a slot keeps its last address, which may belong to another cluster's pod by now
check_hostname() {
	if [[ -n $1 ]] && [[ $1 != "${HAPROXY_SERVER_NAME}" ]]; then
		log ERROR "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK: it is $1, not ${HAPROXY_SERVER_NAME}"
		exit 1
	fi
}

check_async() {
	local VALUES=$(MYSQL_PWD="${MONITOR_PASSWORD}" ${MYSQL_CMDLINE} -e "select @@hostname;select concat(concat(@@global.read_only,',', @@global.super_read_only));select service_state from performance_schema.replication_connection_status where channel_name='';select service_state from performance_schema.replication_applier_status where channel_name='';")

	# shellcheck disable=SC2207
	local REPLICATION_STATUS=($(echo "$VALUES" | /bin/tr "," "\n"))
	check_hostname "${REPLICATION_STATUS[0]}"
	local READ_ONLY=${REPLICATION_STATUS[1]}
	local SUPER_RO=${REPLICATION_STATUS[2]}
	local REP_IO_STATUS=${REPLICATION_STATUS[3]}
	local REP_SQL_STATUS=${REPLICATION_STATUS[4]}

	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} Super_Read_Only: ${SUPER_RO} Read_Only: ${READ_ONLY} Replica_IO_Running: ${REP_IO_STATUS} Replica_SQL_Running: ${REP_SQL_STATUS}"

	if [[ ${SUPER_RO} == '0' ]] && [[ ${READ_ONLY} == '0' ]] && [[ ${REP_IO_STATUS} != 'ON' ]] && [[ ${REP_SQL_STATUS} != 'ON' ]]; then
		exit_ok
	else
		log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK"
		exit 1
	fi
}

check_gr() {
	local VALUES=$(MYSQL_PWD="${MONITOR_PASSWORD}" ${MYSQL_CMDLINE} -e "select @@hostname;select concat(@@global.read_only,',',@@global.super_read_only,',',m.MEMBER_STATE,',',m.MEMBER_ROLE,',',ifnull(s.COUNT_TRANSACTIONS_REMOTE_IN_APPLIER_QUEUE,0)) from performance_schema.replication_group_members m left join performance_schema.replication_group_member_stats s using (MEMBER_ID) where m.MEMBER_ID = @@global.server_uuid;")

	# shellcheck disable=SC2207
	local REPLICATION_STATUS=($(echo "$VALUES" | /bin/tr "," "\n"))
	check_hostname "${REPLICATION_STATUS[0]}"
	local READ_ONLY=${REPLICATION_STATUS[1]}
	local SUPER_RO=${REPLICATION_STATUS[2]}
	local NODE_STATUS=${REPLICATION_STATUS[3]}
	local MEMBER_ROLE=${REPLICATION_STATUS[4]}
	local APPLIER_QUEUE=${REPLICATION_STATUS[5]}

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
