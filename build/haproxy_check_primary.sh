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

# exists only with slots (crVersion >= 1.4.0)
SLOTS_SOCK='/etc/haproxy/mysql/slots.sock'

# a slot keeps its last address, which may belong to another cluster's pod by now
check_hostname() {
	if [[ -S ${SLOTS_SOCK} ]] && [[ -n $1 ]] && [[ $1 != "${HAPROXY_SERVER_NAME}" ]]; then
		log ERROR "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is NOT OK: it is $1, not ${HAPROXY_SERVER_NAME}"
		exit 1
	fi
}

# clients of the old primary must reconnect, but only once there is a new one:
# a primary that was just slow keeps its sessions
close_old_primary_sessions() {
	local cmd

	[[ -S ${SLOTS_SOCK} ]] || return 0

	# show stat: 1 proxy, 2 server, 5 current sessions, 18 status
	echo 'show stat' | /usr/bin/socat -t 2 stdio "$SLOTS_SOCK" \
		| /usr/bin/awk -F, -v self="${HAPROXY_SERVER_NAME}" \
			'$1 ~ /^mysql-(primary|x|admin)$/ && $2 != self && $2 != "BACKEND" && $5 > 0 && $18 ~ /^DOWN/ { print "shutdown sessions server " $1 "/" $2 }' \
		| while read -r cmd; do
			log INFO "${HAPROXY_SERVER_NAME} is the primary: ${cmd}"
			echo "$cmd" | /usr/bin/socat -t 2 stdio "$SLOTS_SOCK"
		done
}

pass() {
	log INFO "${MYSQL_SERVER_IP}:${MYSQL_SERVER_PORT} for backend ${HAPROXY_PROXY_NAME} is OK"
	close_old_primary_sessions || true
	exit 0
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
		pass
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
		pass
	elif [[ ${MEMBER_ROLE} == 'PRIMARY' ]] && [[ ${SUPER_RO} == '0' ]] && [[ ${READ_ONLY} == '0' ]] && [[ ${NODE_STATUS} == "ONLINE" ]]; then
		pass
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
