#!/usr/bin/env bash
# Checks the AutoHoster firewall from inside a site-like container
# (ROADMAP Step 15: "firewall rules are verified from inside a test
# container"). Run it on the server, as root, after loading
# deploy/firewall/autohoster.nft:
#
#   sudo deploy/firewall/verify.sh \
#       --block 192.168.1.20:8080 \   # the dashboard on its LAN address
#       --block 192.168.1.30:445 \    # the NAS (SMB; 2049 for NFS)
#       --block 192.168.1.30:2049 \
#       --allow deb.debian.org:80     # something on the internet
#
# Always checked, no flags needed:
#   - this server through the container's gateway (SSH, dashboard, MySQL,
#     Docker API, with the ports below), and the default gateway (router);
#   - one site container reaching another site container.
#
# Each target is first tried from this server itself: a target that
# doesn't answer there proves nothing and is reported as SKIP. It creates
# two networks and containers named ahs-fwtest*, and removes them at the end.
set -euo pipefail

IMAGE="busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"
HOST_PORTS=(22 8080 3306 33060 2375)
NETWORK_A="ahs-fwtest1"
NETWORK_B="ahs-fwtest2"
CLIENT="ahs-fwtest-client"
SERVER="ahs-fwtest-server"
TIMEOUT=3

blockTargets=()
allowTargets=()
while [[ $# -gt 0 ]]; do
	case "$1" in
	--block) blockTargets+=("$2"); shift 2 ;;
	--allow) allowTargets+=("$2"); shift 2 ;;
	-h | --help) sed -n '2,21p' "$0"; exit 0 ;;
	*) echo "unknown argument: $1 (see --help)" >&2; exit 2 ;;
	esac
done

if [[ $EUID -ne 0 ]]; then
	echo "run as root (it reads the nftables ruleset and uses the docker CLI)" >&2
	exit 2
fi
if ! nft list table inet autohoster > /dev/null 2>&1; then
	echo "FAIL the table inet autohoster isn't loaded: sudo nft -f deploy/firewall/autohoster.nft" >&2
	exit 1
fi

cleanup() {
	docker rm -f "$CLIENT" "$SERVER" > /dev/null 2>&1 || true
	docker network rm "$NETWORK_A" "$NETWORK_B" > /dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

for network in "$NETWORK_A" "$NETWORK_B"; do
	docker network create --driver bridge \
		-o com.docker.network.bridge.name="$network" \
		-o com.docker.network.bridge.enable_icc=false \
		--label autohoster.fwtest=true "$network" > /dev/null
done
# Same limits as a site: no capabilities, no privilege escalation.
docker run -d --name "$CLIENT" --network "$NETWORK_A" --cap-drop ALL --security-opt no-new-privileges:true \
	"$IMAGE" sleep 600 > /dev/null
docker run -d --name "$SERVER" --network "$NETWORK_B" --cap-drop ALL --security-opt no-new-privileges:true \
	"$IMAGE" nc -lk -p 8000 -e true > /dev/null

failures=0
passes=0
report() { # status, text
	printf '%-5s %s\n' "$1" "$2"
	case "$1" in
	FAIL) failures=$((failures + 1)) ;;
	PASS) passes=$((passes + 1)) ;;
	esac
}

# fromHost HOST PORT: does it answer this server?
fromHost() {
	timeout "$TIMEOUT" bash -c "exec 3<>/dev/tcp/$1/$2" > /dev/null 2>&1
}

# fromContainer HOST PORT: does it answer the test container?
fromContainer() {
	docker exec "$CLIENT" nc -z -w "$TIMEOUT" "$1" "$2" > /dev/null 2>&1
}

# expectBlocked HOST PORT LABEL
expectBlocked() {
	if ! fromHost "$1" "$2"; then
		report SKIP "$3 $1:$2 doesn't answer this server either, so the test proves nothing"
		return
	fi
	if fromContainer "$1" "$2"; then
		report FAIL "$3 $1:$2 is reachable from a site container"
	else
		report PASS "$3 $1:$2 is blocked for site containers"
	fi
}

gatewayA="$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$NETWORK_A")"
for port in "${HOST_PORTS[@]}"; do
	expectBlocked "$gatewayA" "$port" "this server (via the container gateway)"
done

defaultGateway="$(awk '$2 == "00000000" { printf "%d.%d.%d.%d", "0x" substr($3,7,2), "0x" substr($3,5,2), "0x" substr($3,3,2), "0x" substr($3,1,2); exit }' /proc/net/route)"
if [[ -n "$defaultGateway" ]]; then
	for port in 22 53 80 443; do
		expectBlocked "$defaultGateway" "$port" "your router (default gateway)"
	done
fi

serverIP="$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NETWORK_B\").IPAddress}}" "$SERVER")"
expectBlocked "$serverIP" 8000 "another site's container"

for target in "${blockTargets[@]}"; do
	expectBlocked "${target%:*}" "${target##*:}" "--block"
done

for target in "${allowTargets[@]}"; do
	if fromContainer "${target%:*}" "${target##*:}"; then
		report PASS "--allow ${target} is reachable from site containers (DNS works too)"
	else
		report FAIL "--allow ${target} is not reachable from site containers (check DNS_SERVERS_V4 and the internet connection)"
	fi
done

echo
echo "$passes passed, $failures failed"
if [[ $failures -gt 0 ]]; then
	exit 1
fi
if [[ $passes -eq 0 ]]; then
	echo "nothing was actually tested; add --block targets that answer this server" >&2
	exit 1
fi
