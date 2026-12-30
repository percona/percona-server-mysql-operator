#!/bin/bash

set -e
set -o xtrace

MYSQL_PORT=3306
MYSQLX_PORT=33060
MYSQL_ADMIN_PORT=33062

# must be >= max cluster size
MAX_SLOTS="${HA_MAX_SLOTS}"

path_to_haproxy_cfg='/etc/haproxy/mysql'
# ordinals of the current peers, written by haproxy_update_slots.sh
path_to_slots="${path_to_haproxy_cfg}/slots"

# haproxy resolvers don't use the resolv.conf search list, so servers need the full name
DOMAIN=$(awk '/^search/ { print $2; exit }' /etc/resolv.conf)

# haproxy ignores a server's tcp-ut unless its address family is known when the config is parsed,
# which a hostname alone doesn't give; the cluster's family is the pod's
ADDR_FAMILY='ipv4@'
if [[ ${POD_IP} == *:* ]]; then
	ADDR_FAMILY='ipv6@'
fi

# inter is also the external check's whole budget ('timeout check' doesn't apply),
# so keep it well above a check on a loaded primary (2s+ seen under sysbench)
# fastinter/downinter: confirm a failure and recheck a down server quickly
SERVER_OPTIONS=${HA_SERVER_OPTIONS:-'inter 5000 fastinter 1000 downinter 2000 rise 1 fall 2 check weight 1'}

send_proxy=''
if [[ ${IS_PROXY_PROTOCOL} == "yes" ]]; then
	send_proxy='send-proxy-v2'
fi

log() {
	local message=$1
	local date=$(/usr/bin/date +"%d/%b/%Y:%H:%M:%S.%3N")

	echo "{\"time\":\"${date}\", \"message\": \"${message}\"}"
}

# init-state is available since haproxy 3.1
supports_init_state() {
	local version
	version=$(haproxy -v | awk '/version/ { print $3; exit }')
	[ "$(printf '%s\n' 3.1 "${version%%-*}" | sort -V | head -n1)" = 3.1 ]
}

# separate from 'resolvers kubernetes' in haproxy-global.cfg, which a custom config replaces.
# servers keep their last address when dns fails or a pod is gone; health checks take them down
emit_resolvers() {
	cat <<-EOF
		resolvers mysql
		  parse-resolv-conf
		  hold nx 1d
		  hold other 1d
		  hold refused 1d
		  hold timeout 1d

	EOF
}

# haproxy_update_slots.sh and haproxy_check_primary.sh need an admin socket,
# and a custom config may not have one
emit_global() {
	cat <<-EOF
		global
		  stats socket ${path_to_haproxy_cfg}/slots.sock mode 600 level admin

	EOF
}

emit_backend() {
	local name=$1
	local port=$2
	local check_script=$3
	local extra=$4
	local tracked=$5
	local fqdn_suffix="${CLUSTER_NAME}-mysql${DOMAIN:+.${DOMAIN}}"

	# servers tracking another backend mirror its state instead of running their own checks.
	# the others start down (also when leaving maint) until their first check passes
	local options="${SERVER_OPTIONS}${INIT_STATE:+ ${INIT_STATE}}"
	if [ -n "$tracked" ]; then
		# padded, so a leading or trailing check is stripped too
		options=" ${SERVER_OPTIONS} "
		options="${options// check / }"
		options="${options# }"
		options="${options% }"
	fi

	# writes must go to a single server even if two pass the primary check
	local balance=first
	local keepalive='' tcp_ut=''
	if [ "$name" = mysql-replicas ]; then
		balance=roundrobin
		# a down replica keeps its sessions, so close them ~30s after its node or network is gone.
		# tcp-ut has no effect on default-server.
		# not on the primary: tcp-ut would also cut a long write that mysqld is slow to read
		keepalive=$'\n  srvtcpka-idle 10s\n  srvtcpka-intvl 5s\n  srvtcpka-cnt 4'
		tcp_ut=' tcp-ut 30s'
	fi

	# no on-marked-down shutdown-sessions: a stalled primary would lose its sessions.
	# haproxy_check_primary.sh closes them once another server is the primary
	# init-addr libc: with none alone, slot 0's first check runs before dns answers and the next is inter later
	cat <<-EOF
		backend ${name}
		  mode tcp
		  option srvtcpka${keepalive}
		  balance ${balance}
		  option external-check
		  external-check command /opt/percona/${check_script}
		  default-server ${options} resolvers mysql init-addr libc,none ${extra}
	EOF

	local i server disabled
	# with init-state down, a tracking server stays up after a (re)start until the server it
	# tracks changes state, so pick the primary explicitly
	if [ -n "$tracked" ]; then
		echo "  tcp-request content reject if { nbsrv(${tracked}) eq 0 }"
		for i in $(seq 0 $((MAX_SLOTS - 1))); do
			server="${CLUSTER_NAME}-mysql-${i}"
			echo "  use-server ${server} if { srv_is_up(${tracked}/${server}) }"
		done
	fi

	# one slot per pod ordinal; slots of pods that aren't peers start disabled
	# (MAINT) until haproxy_update_slots.sh flips them to ready
	for i in $(seq 0 $((MAX_SLOTS - 1))); do
		server="${CLUSTER_NAME}-mysql-${i}"
		disabled=' disabled'
		if [ -n "$INIT_STATE" ] && [ -f "$path_to_slots" ] && grep -qx "$i" "$path_to_slots"; then
			disabled=''
		fi
		echo "  server ${server} ${ADDR_FAMILY}${server}.${fqdn_suffix}:${port}${disabled}${tcp_ut}${tracked:+ track ${tracked}/${server}}"
	done
}

configure_slots() {
	INIT_STATE=''
	if supports_init_state; then
		INIT_STATE='init-state down'
	fi

	{
		emit_global
		emit_resolvers
		emit_backend mysql-primary "$MYSQL_PORT" haproxy_check_primary.sh "$send_proxy"
		emit_backend mysql-replicas "$MYSQL_PORT" haproxy_check_replicas.sh "$send_proxy"
		emit_backend mysql-x "$MYSQLX_PORT" haproxy_check_primary.sh "$send_proxy" mysql-primary
		emit_backend mysql-admin "$MYSQL_ADMIN_PORT" haproxy_check_primary.sh '' mysql-primary
	} >"$path_to_haproxy_cfg/haproxy.cfg"

	path_to_custom_global_cnf='/etc/haproxy-custom'
	if [ -f "$path_to_custom_global_cnf/haproxy-global.cfg" ]; then
		haproxy -c -f "$path_to_custom_global_cnf/haproxy-global.cfg" -f "$path_to_haproxy_cfg/haproxy.cfg"
	fi

	haproxy -c -f /opt/percona/haproxy-global.cfg -f "$path_to_haproxy_cfg/haproxy.cfg"

	# without init-state the slots start disabled even after a restart, so enable them again
	if [ -z "$INIT_STATE" ] && [ -f "$path_to_slots" ]; then
		sed "s/^/${CLUSTER_NAME}-mysql-/" "$path_to_slots" | /opt/percona/haproxy_update_slots.sh &
	fi
}

echo "${CLUSTER_TYPE}" >/tmp/cluster_type

if [ "$1" = 'haproxy' ]; then
	# set for crVersion >= 1.4.0; without it haproxy_add_mysql_nodes.sh writes the config
	if [ -n "${HA_MAX_SLOTS}" ]; then
		configure_slots
	elif [ ! -f '/etc/haproxy/mysql/haproxy.cfg' ]; then
		cp /opt/percona/haproxy.cfg /etc/haproxy/mysql
	fi

	custom_conf='/etc/haproxy-custom/haproxy.cfg'
	if [ -f "$custom_conf" ]; then
		log "haproxy -c -f $custom_conf -f /etc/haproxy/mysql/haproxy.cfg"
		haproxy -c -f $custom_conf -f /etc/haproxy/mysql/haproxy.cfg || EC=$?
		if [ -n "$EC" ]; then
			log "The custom config $custom_conf is not valid and will be ignored."
		fi
	fi

	haproxy_opt='-W -db '
	if [ -f "$custom_conf" -a -z "$EC" ]; then
		haproxy_opt+="-f $custom_conf "
	else
		haproxy_opt+='-f /opt/percona/haproxy-global.cfg '
	fi

	haproxy_opt+='-f /etc/haproxy/mysql/haproxy.cfg -p /etc/haproxy/mysql/haproxy.pid -S /etc/haproxy/mysql/haproxy-main.sock'

	if [ -f '/etc/haproxy/config/haproxy.cfg' ]; then
		haproxy_opt="${haproxy_opt} -f /etc/haproxy/config/haproxy.cfg"
	fi
fi

DEFAULT_RLIMIT_NOFILE=1048576
RLIMIT_NOFILE=${HA_RLIMIT_NOFILE:-${DEFAULT_RLIMIT_NOFILE}}
hard_limit=$(ulimit -Hn)
if ! [[ ${RLIMIT_NOFILE} =~ ^[0-9]+$ ]]; then
	log "HA_RLIMIT_NOFILE is not a valid integer ('${RLIMIT_NOFILE}'), falling back to ${DEFAULT_RLIMIT_NOFILE}."
	RLIMIT_NOFILE=${DEFAULT_RLIMIT_NOFILE}
fi
if [[ ${hard_limit} =~ ^[0-9]+$ ]] && [[ ${RLIMIT_NOFILE} -gt ${hard_limit} ]]; then
	log "Requested open file limit (${RLIMIT_NOFILE}) exceeds hard limit (${hard_limit}), clamping."
	RLIMIT_NOFILE=${hard_limit}
fi
if ! ulimit -n "${RLIMIT_NOFILE}"; then
	log "Failed to set open file limit to ${RLIMIT_NOFILE}, continuing with $(ulimit -n)."
fi

exec "$@" ${haproxy_opt}
