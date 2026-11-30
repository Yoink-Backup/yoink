#!/bin/sh
# The switchover actions of procedures/switchover/opentofu (manifests.yaml), in the OpenTofu project's image, which has
# no interpreter but its BusyBox shell: plan an OpenTofu configuration to a file, and apply exactly that file.
#
#   tofu.sh plan|destroy-plan <module> <allow-destroy> [<name>=<value>...]
#       copies the configuration from the module source (any source `tofu init -from-module` takes: an HTTPS archive,
#       a registry module, an object store) into a scratch directory, initialises it with the backend the
#       configuration declares and plans it (destroy-plan: plans its destruction) with the variables given, into
#       /work/out/plan/plan.tfplan, the binding output plan; it writes the plan as text (/work/out/plan.txt) and as
#       tofu's JSON (/work/out/plan.json). A plan that destroys or replaces a resource fails unless <allow-destroy> is
#       true, so that nobody can apply it by mistake; a destroy plan always may.
#   tofu.sh apply <module>
#       initialises the configuration the same way and applies the plan of the binding plan (/bindings/plan/plan.tfplan)
#       exactly: tofu refuses a plan whose state changed since it was made.
#   tofu.sh check <module> <destroy> [<name>=<value>...]
#       exits 0 when a fresh plan (a destroy plan when <destroy> is true) has nothing to change: the plan was applied.
#
# Every file of the binding backend (/bindings/backend/<NAME>) becomes the environment variable NAME, so that the
# backend and the providers find their credentials as they document them (TF_HTTP_PASSWORD, AWS_ACCESS_KEY_ID, ...).
# Each command writes its summary to /work/out/summary.json.
set -eu

mode=$1
module=$2
shift 2

if [ -d /bindings/backend ]; then
	for file in /bindings/backend/*; do
		[ -f "$file" ] || continue
		name=${file##*/}
		export "$name=$(cat "$file")"
	done
fi
export HOME=/tmp TF_IN_AUTOMATION=1 TF_INPUT=0 TF_DATA_DIR=/tmp/tofu-data
mkdir -p /tmp/configuration /work/out
cd /tmp/configuration

json() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
summary() { printf '{"action": "%s", "module": "%s", %s}\n' "$1" "$(json "$module")" "$2" | tee /work/out/summary.json; }

tofu init -input=false -no-color -from-module="$module" >&2

case $mode in
plan | destroy-plan)
	allow=$1
	shift
	set -- "$@" END
	while [ "$1" != END ]; do
		set -- "$@" "-var=$1"
		shift
	done
	shift
	destroy=""
	[ "$mode" = destroy-plan ] && destroy=-destroy && allow=true
	mkdir -p /work/out/plan
	code=0
	tofu plan -input=false -no-color -detailed-exitcode $destroy -out=/work/out/plan/plan.tfplan "$@" >&2 || code=$?
	[ "$code" -eq 1 ] && exit 1
	tofu show -no-color /work/out/plan/plan.tfplan >/work/out/plan.txt
	tofu show -json /work/out/plan/plan.tfplan >/work/out/plan.json
	# the resource changes alone: the drift before them and the output changes after them hold actions too
	changes=""
	grep -q '"resource_changes":' /work/out/plan.json &&
		changes=$(sed 's/.*"resource_changes":\[//; s/\],"output_changes":.*//; s/\],"prior_state":.*//; s/\],"configuration":.*//' /work/out/plan.json)
	count() { printf '%s' "$changes" | grep -o "\"actions\":\[$1\]" | wc -l | tr -d ' '; }
	creates=$(count '"create"')
	updates=$(count '"update"')
	deletes=$(count '"delete"')
	replaces=$(($(count '"delete","create"') + $(count '"create","delete"')))
	ok=true
	[ "$allow" != true ] && [ $((deletes + replaces)) -gt 0 ] && ok=false
	changed=false
	[ "$code" -eq 2 ] && changed=true
	summary "tofu-$mode" "\"changes\": $changed, \"create\": $creates, \"update\": $updates, \"delete\": $deletes, \"replace\": $replaces, \"ok\": $ok"
	[ "$ok" = true ] || {
		echo "the plan destroys or replaces resources: set allowDestroy to true once you reviewed /work/out/plan.txt" >&2
		exit 1
	}
	;;
apply)
	tofu apply -input=false -no-color /bindings/plan/plan.tfplan >&2
	summary tofu-apply-plan '"applied": true, "ok": true'
	;;
check)
	destroy=""
	[ "$1" = true ] && destroy=-destroy
	shift
	set -- "$@" END
	while [ "$1" != END ]; do
		set -- "$@" "-var=$1"
		shift
	done
	shift
	code=0
	tofu plan -input=false -no-color -detailed-exitcode -lock=false $destroy "$@" >&2 || code=$?
	[ "$code" -eq 1 ] && exit 1
	if [ "$code" -eq 0 ]; then
		summary tofu-check '"changes": false, "ok": true'
	else
		summary tofu-check '"changes": true, "ok": false'
		exit 1
	fi
	;;
*)
	echo "unknown mode $mode" >&2
	exit 2
	;;
esac
