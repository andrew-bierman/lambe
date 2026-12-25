# The host side of internal/worker, run by sh -c for every operation.
#
#   $1 operation   $2 workspace root   $3 workspace key
#   $4 nonce       $5 expected workspace path, or empty
#
# POSIX sh plus sleep, awk, and a ps with -A, -o, and -p. Results are stdout
# lines starting with "@lambe "; hook output and diagnostics go to stderr.
#
# Everything lambe records lives in a control directory whose name no
# sanitized key can produce:
#   agent/KEY/NONCE  process group of the running agent
#   op/KEY/NONCE     process group of the running hook, gate, or create/remove
#   env/KEY/NONCE    environment of a prepared launch; also its permission
#   new/KEY          the workspace is only partly created or removed
#   tmp/NONCE        records being written
set -u
op=$1 root=$2 key=$3 nonce=$4 want=$5
shift 5

say() { printf '@lambe %s\n' "$*"; }
fail() {
	echo "lambe: $*" >&2
	exit 97
}
nap() { sleep 0.2 2>/dev/null || sleep 1; }

# ident PID prints an identity that survives exec but not pid reuse. Linux's
# ps derives start times from the wall clock, so prefer the kernel's own.
ident() {
	if [ -r /proc/self/stat ]; then
		st=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
		# shellcheck disable=SC2086 # split into fields after the command name
		set -- ${st##*)}
		[ $# -ge 20 ] || return 1
		shift 19
		echo "$boot $1"
	else
		st=$(LC_ALL=C TZ=UTC0 ps -o lstart= -p "$1" 2>/dev/null)
		[ -n "$st" ] || return 1
		# shellcheck disable=SC2086 # normalize padding
		echo "$boot" $st
	fi
}

# load SLOT reads the slot's record into rgen, rpg, and rid. Records are moved
# into place complete, so a truncated one was cut short when the host itself
# went down, and its processes with it.
load() {
	for f in "$1"/*; do
		[ -f "$f" ] || continue
		rgen=${f##*/} rpg='' rid=''
		{
			read -r rpg
			read -r rid
		} <"$f" || {
			[ ! -f "$f" ] || rm -f -- "$f" || fail "cannot remove truncated record $f"
			continue
		}
		case $rpg in '' | *[!0-9]* | 0 | 1) fail "corrupt process record $f" ;; esac
		return 0
	done
	return 1
}

# live reports whether the loaded record's group still has a process. The
# leader may have exited, but its number cannot be reused while members
# remain. A failed listing counts as live.
live() {
	if now=$(ident "$rpg"); then
		[ "$now" = "$rid" ] || return 1
	else
		[ "${rid%% *}" = "$boot" ] || return 1
	fi
	[ -n "$(ps -A -o pid= -o pgid= -o stat= | awk -v g="$rpg" -v me=$$ '
		$1 == me { ok = 1 }
		$2 == g && $3 !~ /^Z/ { print $1 }
		END { if (!ok) print "unknown" }')" ]
}

await() {
	end=$(($(date +%s) + $1))
	while live; do
		[ "$(date +%s)" -lt "$end" ] || return 1
		nap
	done
}

# clear SLOT NONCE frees the slot unless another record has taken it.
clear() {
	rm -f -- "$1/$2"
	rmdir -- "$1" 2>/dev/null
	return 0
}

# claim SLOT records this process group, atomically and only when free: mv
# renames a filled directory into place, or nests it inside a taken slot.
claim() {
	id=$(ident "$pg") || fail "cannot identify process group $pg"
	(umask 077 && mkdir -- "$ctl/tmp/$nonce" && printf '%s\n' "$pg" "$id" >"$ctl/tmp/$nonce/$nonce") ||
		fail "cannot write to $ctl"
	rmdir -- "$1" 2>/dev/null
	mv -f -- "$ctl/tmp/$nonce" "$1" 2>/dev/null
	[ ! -f "$1/$nonce" ] || return 0
	rm -rf -- "${1:?}/$nonce" "$ctl/tmp/$nonce"
	return 1
}

# stop SLOT GRACE [NONCE] ends the recorded group and sets state.
stop() {
	state=none
	load "$1" || return 0
	[ -z "${3-}" ] || [ "$rgen" = "$3" ] || return 0
	state=exited
	if live; then
		[ "$rpg" != "$pg" ] || fail "ssh sessions share process group $pg"
		state=stopped
		if [ "$2" = 0 ] || ! { kill -s TERM -- "-$rpg" 2>/dev/null; await "$2"; }; then
			kill -s KILL -- "-$rpg" 2>/dev/null
			await 10 || fail "process group $rpg survived SIGKILL"
		fi
	fi
	clear "$1" "$rgen"
}

# sweep PID kills the rest of this process group, sparing PID with its
# ancestors and descendants so that a result can still be reported.
sweep() {
	n=0
	while [ "$n" -lt 50 ]; do
		n=$((n + 1))
		found=$(ps -A -o pid= -o ppid= -o pgid= -o stat= | awk -v g="$pg" -v me="$1" '
			{ up[$1] = $2 }
			$3 == g && $4 !~ /^Z/ { group[$1] = 1 }
			END {
				for (p = me; p > 1 && !(p in keep); p = up[p]) keep[p] = 1
				for (p in group) {
					if (p in keep) continue
					n = 0
					for (q = p; q > 1 && q != me && n < 999; q = up[q]) n++
					if (q != me) print p
				}
			}')
		[ -n "$found" ] || return 0
		# shellcheck disable=SC2086 # a list of pids
		kill -s KILL $found 2>/dev/null
		[ "$n" -lt 5 ] || nap
	done
}

# run SECONDS COMMAND runs one hook or gate in the workspace and sets rc. The
# command stays in the foreground: a background job would ignore SIGINT.
run() {
	cd -- "$ws" || fail "cannot enter $ws"
	(
		sleep "$1" >/dev/null
		say hook timeout
		sweep "$(exec sh -c 'echo "$PPID"')"
	) 2>/dev/null &
	watch=$!
	# The shell's own report of a killed command is noise in its output.
	exec 5>&2 2>/dev/null
	(
		LAMBE_HOST_ENV=$hostenv
		export LAMBE_HOST_ENV
		# The host environment goes last: login profiles often reset PATH.
		# shellcheck disable=SC2016 # expanded by the inner shell
		exec sh -lc 'eval "$LAMBE_HOST_ENV"; unset LAMBE_HOST_ENV
'"$2"
	) >&5 2>&5 5>&-
	rc=$?
	kill -s KILL "$watch"
	wait "$watch"
	sweep $$
	exec 2>&5 5>&-
	cd -- "$root" || fail "cannot enter $root"
	say hook exit "$rc"
}

# begin takes the workspace's operation slot from any abandoned predecessor:
# lambe runs one at a time, so an older one has lost its client.
begin() {
	stop "$ctl/op/$key" 0
	claim "$ctl/op/$key" || fail "another operation is running on $ws"
}
finish() {
	clear "$ctl/op/$key" "$nonce"
	say "$*"
	say "done"
	exit 0
}

is_workspace() { [ -d "$ws" ] && [ ! -L "$ws" ]; }
absent() { [ ! -e "$ws" ] && [ ! -L "$ws" ]; }

case $op in
launch)
	# Stdout is the agent's protocol stream; keep it and stdin out of reach.
	exec 4<&0 3>&1 </dev/null >&2
	;;
prepare) ;;
*)
	hostenv=$(cat)
	exec </dev/null
	;;
esac

# shellcheck disable=SC2088 # a literal tilde from the configuration
case $root in "~/"*) root=${HOME:?}/${root#??} ;; esac
[ "$op" != ensure ] || mkdir -p -- "$root" || fail "cannot create workspace root $root"
if [ ! -e "$root" ] && { [ "$op" = stop ] || [ "$op" = remove ] || [ "$op" = abort ]; }; then
	say agent none
	say "done"
	exit 0
fi
cd -- "$root" || fail "cannot enter workspace root $root"
root=$(pwd -P)
ws=$root/$key
[ -z "$want" ] || [ "$want" = "$ws" ] || fail "$want is not the workspace $ws"
ctl=$root/.lambe+control
(umask 077 && mkdir -p -- "$ctl/agent" "$ctl/op" "$ctl/env" "$ctl/new" "$ctl/tmp") || fail "cannot create $ctl"
new=$ctl/new/$key

pg=$(ps -o pgid= -p $$ 2>/dev/null | tr -d ' ')
case $pg in '' | *[!0-9]* | 0 | 1) fail "ps cannot report this process group; a POSIX ps is required" ;; esac
boot=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || sysctl -n kern.bootsessionuuid 2>/dev/null || echo unknown)

case $op in
ensure) # TIMEOUT HOOK
	begin
	absent || is_workspace || fail "workspace $ws is not a directory"
	if [ -e "$new" ]; then
		rm -rf -- "$ws" || fail "cannot clear the incomplete workspace $ws"
	fi
	[ ! -d "$ws" ] || finish workspace old "$ws"
	: >"$new" || fail "cannot write to $ctl"
	mkdir -m 750 -- "$ws" || fail "cannot create workspace $ws"
	if [ -n "$2" ]; then
		run "$1" "$2"
		if [ "$rc" != 0 ]; then
			rm -rf -- "$ws" && rm -f -- "$new"
			finish workspace failed
		fi
	fi
	rm -f -- "$new" || fail "cannot write to $ctl"
	finish workspace new "$ws"
	;;
remove) # TIMEOUT HOOK GRACE
	begin
	rm -rf -- "$ctl/env/$key"
	stop "$ctl/agent/$key" "$3"
	if ! absent; then
		is_workspace || fail "workspace $ws is not a directory"
		[ -z "$2" ] || [ -e "$new" ] || run "$1" "$2"
		: >"$new" || fail "cannot write to $ctl"
		rm -rf -- "$ws" || fail "cannot remove workspace $ws"
	fi
	rm -f -- "$new"
	finish workspace removed
	;;
run) # TIMEOUT COMMAND
	begin
	is_workspace && [ ! -e "$new" ] || fail "workspace $ws is missing or incomplete"
	run "$1" "$2"
	finish command finished
	;;
abort) # NONCE
	stop "$ctl/op/$key" 0 "$1"
	say "done"
	;;
prepare) # GRACE
	rm -rf -- "$ctl/env/$key"
	stop "$ctl/agent/$key" "$1"
	is_workspace && [ ! -e "$new" ] || fail "workspace $ws is missing or incomplete"
	(umask 077 && mkdir -- "$ctl/env/$key" && cat >"$ctl/env/$key/$nonce") || fail "cannot write to $ctl"
	say "done"
	;;
launch) # ARGV...
	is_workspace || fail "workspace $ws is missing"
	slot=$ctl/agent/$key
	if load "$slot"; then
		! live || fail "an agent is already running in $ws"
		clear "$slot" "$rgen"
	fi
	claim "$slot" || fail "an agent is already starting in $ws"
	# Claiming before spending the permission means a concurrent stop, which
	# revokes before it looks at the slot, always sees one or the other.
	envfile=$ctl/env/$key/$nonce.used
	if ! mv -f -- "$ctl/env/$key/$nonce" "$envfile" 2>/dev/null; then
		clear "$slot" "$nonce"
		fail "this launch was revoked or already used"
	fi
	# shellcheck disable=SC2016 # expanded by the inner shell
	exec sh -lc 'lambe_env=$(cat "$1") && rm -f -- "$1" && cd -- "$2" || exit 97
shift 2
eval "$lambe_env"
unset lambe_env
exec "$@" <&4 >&3 3>&- 4<&-' lambe "$envfile" "$ws" "$@" 3>&3 4<&4
	;;
stop) # GRACE NONCE
	if [ -n "$2" ]; then
		rm -f -- "$ctl/env/$key/$2" "$ctl/env/$key/$2.used"
		rmdir -- "$ctl/env/$key" 2>/dev/null
	else
		rm -rf -- "$ctl/env/$key"
	fi
	stop "$ctl/agent/$key" "$1" "$2"
	say agent "$state"
	say "done"
	;;
*) fail "unknown operation $op" ;;
esac
