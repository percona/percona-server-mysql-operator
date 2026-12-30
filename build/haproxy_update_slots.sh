#!/bin/bash

set -o errexit

log() {
	local message=$1
	local date=$(/usr/bin/date +"%d/%b/%Y:%H:%M:%S.%3N")

	echo "{\"time\":\"${date}\", \"message\": \"${message}\"}"
}

SOCK='/etc/haproxy/mysql/slots.sock'
MAX_SLOTS="${HA_MAX_SLOTS:-9}"
BACKENDS='mysql-primary mysql-replicas mysql-x mysql-admin'
# read by haproxy-entrypoint.sh, so a restarted haproxy comes up with the same slots
SLOTS_FILE='/etc/haproxy/mysql/slots'
HAPROXY_CFG='/etc/haproxy/mysql/haproxy.cfg'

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

	# these commands print nothing on success
	if ! out=$(echo "$cmd" | socat -t 5 stdio "$SOCK"); then
		log "ERROR: '${cmd}' failed on ${SOCK}"
		return 1
	fi
	out=$(echo "$out" | tr -d '\n')
	if [ -n "$out" ]; then
		log "ERROR: '${cmd}' -> ${out}"
		return 1
	fi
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

# a manual reload starts from haproxy.cfg, so it has to have the current slots too
update_haproxy_cfg() {
	local slots
	slots=" $(tr '\n' ' ' <"$SLOTS_FILE")"

	awk -v slots="$slots" '
		$1 == "server" {
			sub(/ disabled/, "")
			ordinal = $2
			sub(/.*-/, "", ordinal)
			if (!index(slots, " " ordinal " ")) sub(/:[0-9]+/, "& disabled")
		}
		{ print }
	' "$HAPROXY_CFG" >"${HAPROXY_CFG}.tmp"
	mv "${HAPROXY_CFG}.tmp" "$HAPROXY_CFG"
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

	# peers are every pod of the statefulset, ready or not, by name
	# (<cluster>-mysql-N.<cluster>-mysql...). a slot exists for each pod; whether it
	# takes traffic is up to the health checks, so a restarting pod keeps its slot
	local -A present=()
	local pod ordinal i
	for mysql_host in "${peers[@]}"; do
		pod=${mysql_host%%.*}
		ordinal=${pod##*-}
		if [[ ${pod} != "${CLUSTER_NAME}-mysql-${ordinal}" || ! ${ordinal} =~ ^[0-9]+$ ]]; then
			log "ERROR: unexpected peer ${mysql_host}"
			continue
		fi
		if [ "$ordinal" -ge "$MAX_SLOTS" ]; then
			log "ERROR: ${pod} has no slot, only ${MAX_SLOTS} slots; raise HA_MAX_SLOTS"
			continue
		fi
		present[$ordinal]=1
	done

	if [ "${#present[@]}" -eq 0 ]; then
		log 'No usable peers, leaving slots as they are'
		exit 0
	fi

	printf '%s\n' "${!present[@]}" | sort -n >"${SLOTS_FILE}.tmp"
	mv "${SLOTS_FILE}.tmp" "$SLOTS_FILE"

	if ! wait_for_haproxy; then
		log "ERROR: haproxy is not answering on ${SOCK}"
		exit 1
	fi

	update_haproxy_cfg

	# try every slot, then fail so peer-list restarts and retries the whole set
	local be server state cmd failed=0
	for be in $BACKENDS; do
		for i in $(seq 0 $((MAX_SLOTS - 1))); do
			server="${be}/${CLUSTER_NAME}-mysql-${i}"
			state=$(haproxy_server_admin_state "$be" "${CLUSTER_NAME}-mysql-${i}")

			if [ -n "${present[$i]}" ]; then
				[ "$state" != ready ] || continue
				cmd="set server ${server} state ready"
				# haproxy < 3.1 has no init-state, so keep it out of rotation until a check passes.
				# the other backends track mysql-primary
				if [[ $be == mysql-primary || $be == mysql-replicas ]]; then
					cmd+="; set server ${server} health down"
				fi
				haproxy_socket_cmd "$cmd" || failed=1
			elif [ "$state" != maint ]; then
				haproxy_socket_cmd "set server ${server} state maint" || failed=1
				haproxy_socket_cmd "shutdown sessions server ${server}" || failed=1
			fi
		done
	done

	if [ "$failed" -ne 0 ]; then
		exit 1
	fi
}

main
exit 0
