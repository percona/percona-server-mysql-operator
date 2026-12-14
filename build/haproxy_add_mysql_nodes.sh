#!/bin/bash

set -o errexit

log() {
	local message=$1
	local date=$(/usr/bin/date +"%d/%b/%Y:%H:%M:%S.%3N")

	echo "{\"time\":\"${date}\", \"message\": \"${message}\"}"
}

SOCK="${HA_STATS_SOCKET:-/etc/haproxy/mysql/haproxy.sock}"
MAX_SLOTS="${HA_MAX_SLOTS:-9}"
BACKENDS='mysql-primary mysql-replicas mysql-x mysql-admin'
# read by haproxy-entrypoint.sh, so a restarted haproxy comes up with the same slots
SLOTS_FILE='/etc/haproxy/mysql/slots'
DOMAIN=$(awk '/^search/ { print $2; exit }' /etc/resolv.conf)

resolve() {
	getent ahosts "$1" | awk 'NR == 1 { print $1 }'
}

# peer names carry the pod IP (10-244-3-21.<svc>...); a just-ready pod's name may
# not resolve yet, so read IPv4 straight from the name
peer_ip() {
	local label=${1%%.*}
	if [[ $label =~ ^[0-9]+-[0-9]+-[0-9]+-[0-9]+$ ]]; then
		echo "${label//-/.}"
	else
		resolve "$1"
	fi
}

# a fresh pod runs this before haproxy has opened its socket
wait_for_haproxy() {
	local i
	for i in $(seq 1 30); do
		if echo 'show info' | socat -t 2 stdio "$SOCK" 2>/dev/null | grep -q '^Name:'; then
			return 0
		fi
		sleep 1
	done
	return 1
}

haproxy_socket_cmd() {
	local cmd=$1
	local out

	out=$(echo "$cmd" | socat -t 5 stdio "$SOCK" | tr -d '\n')
	if [ -n "$out" ]; then
		log "'${cmd}' -> ${out}"
	fi
	return 0
}

# prints maint, ready or unknown (socket error)
haproxy_server_admin_state() {
	local backend=$1
	local server=$2
	local admin

	admin=$(echo "show servers state ${backend}" | socat -t 5 stdio "$SOCK" | awk -v s="$server" '$4 == s { print $7 }')
	if [ -z "$admin" ]; then
		echo unknown
	# 0x01: forced maint, from 'state maint' or 'disabled' in haproxy.cfg
	elif ((admin & 0x01)); then
		echo maint
	else
		echo ready
	fi
}

main() {
	log "Running $0"

	local peers=()
	local mysql_host
	while read -r mysql_host; do
		if [ -n "$mysql_host" ]; then
			peers+=("$mysql_host")
		fi
	done

	if [ "${#peers[@]}" -eq 0 ]; then
		log 'Could not find PEERS ...'
		exit 0
	fi

	# peers are the ready pods, named by IP (10-244-3-21.<cluster>-mysql-proxy...).
	# a slot is a pod ordinal, so find the slot whose pod name resolves to the peer's IP
	local -A peer_ips=() present=()
	local ip i unmatched=0
	for mysql_host in "${peers[@]}"; do
		ip=$(peer_ip "$mysql_host")
		if [ -z "$ip" ]; then
			log "ERROR: can't resolve peer ${mysql_host}"
			unmatched=$((unmatched + 1))
			continue
		fi
		peer_ips[$ip]=$mysql_host
	done

	# a recreated pod's name can resolve to its old IP until the DNS cache expires (30s)
	local -A slot_ip=() ip_slots=()
	for _ in $(seq 1 40); do
		slot_ip=()
		ip_slots=()
		for i in $(seq 0 $((MAX_SLOTS - 1))); do
			ip=$(resolve "${CLUSTER_NAME}-mysql-${i}.${CLUSTER_NAME}-mysql${DOMAIN:+.${DOMAIN}}")
			[ -n "$ip" ] || continue
			slot_ip[$i]=$ip
			ip_slots[$ip]=$((${ip_slots[$ip]:-0} + 1))
		done

		# a deleted pod's cached address can be reused by another pod;
		# an IP that two slots resolve to tells nothing about either
		for i in "${!slot_ip[@]}"; do
			ip=${slot_ip[$i]}
			if [ -n "${peer_ips[$ip]}" ] && [ "${ip_slots[$ip]}" -eq 1 ]; then
				present[$i]=1
				unset "peer_ips[$ip]"
			fi
		done
		[ "${#peer_ips[@]}" -gt 0 ] || break
		sleep 1
	done

	# an unmatched peer may be the pod behind any slot, so don't park slots in this run
	unmatched=$((unmatched + ${#peer_ips[@]}))
	for ip in "${!peer_ips[@]}"; do
		log "ERROR: no slot for peer ${peer_ips[$ip]} (${ip}); HA_MAX_SLOTS=${MAX_SLOTS}"
	done

	# with unmatched peers, keep the slots already recorded: one of them is that peer's
	{
		printf '%s\n' "${!present[@]}"
		if [ "$unmatched" -gt 0 ] && [ -f "$SLOTS_FILE" ]; then
			cat "$SLOTS_FILE"
		fi
	} | sort -nu >"${SLOTS_FILE}.tmp"
	mv "${SLOTS_FILE}.tmp" "$SLOTS_FILE"

	if ! wait_for_haproxy; then
		log "ERROR: haproxy is not answering on ${SOCK}"
		exit 1
	fi

	local be server state
	for be in $BACKENDS; do
		for i in $(seq 0 $((MAX_SLOTS - 1))); do
			server="${be}/${CLUSTER_NAME}-mysql-${i}"
			state=$(haproxy_server_admin_state "$be" "${CLUSTER_NAME}-mysql-${i}")

			if [ -n "${present[$i]}" ]; then
				[ "$state" != ready ] || continue
				# init-state down keeps it out of rotation until a check passes
				haproxy_socket_cmd "set server ${server} state ready"
			elif [ "$state" != maint ] && [ "$unmatched" -eq 0 ]; then
				haproxy_socket_cmd "set server ${server} state maint"
				haproxy_socket_cmd "shutdown sessions server ${server}"
			fi
		done
	done

}

main
exit 0
