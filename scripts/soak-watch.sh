#!/usr/bin/env bash
# Read-only soak checkpoint watcher for remora (Plan 18, §4.9).
# Performs GET-only management API reads (plus optional read-only docker logs/stats) and prints a Markdown summary.
# Zero inference traffic, zero load generation, zero mutations.
#
# Env:
#   REMORA_URL                 (required) Base URL of remora, e.g. http://127.0.0.1:8080
#   REMORA_TOKEN               (required) API token with at least "read" scope
#   SOAK_WINDOW                (optional) Lookback window, e.g. 30m, 1h, 6h, 24h, 2d (default: 1h)
#   SOAK_SUBSCRIPTION_PROVIDER (optional) Subscription provider name to time GET /api/logs?provider=...
#   REMORA_CONTAINER           (optional) Container name/ID for read-only docker logs & docker stats checks
set -euo pipefail

: "${REMORA_URL:?set REMORA_URL}"
: "${REMORA_TOKEN:?set REMORA_TOKEN}"

for cmd in curl jq awk; do
	if ! command -v "$cmd" >/dev/null 2>&1; then
		echo "soak-watch: missing required command: $cmd" >&2
		exit 2
	fi
done

base_url="${REMORA_URL%/}"
window="${SOAK_WINDOW:-1h}"

if [[ ! $window =~ ^([0-9]+)([smhd])$ ]]; then
	echo "soak-watch: invalid SOAK_WINDOW=$window (want e.g. 30m, 1h, 6h, 24h, 2d)" >&2
	exit 2
fi

amount="${BASH_REMATCH[1]}"
unit="${BASH_REMATCH[2]}"
case "$unit" in
s)
	window_secs="$amount"
	docker_since="${amount}s"
	;;
m)
	window_secs=$((amount * 60))
	docker_since="${amount}m"
	;;
h)
	window_secs=$((amount * 3600))
	docker_since="${amount}h"
	;;
d)
	window_secs=$((amount * 86400))
	docker_since="$((amount * 24))h"
	;;
esac

if [ "$window_secs" -le 0 ]; then
	echo "soak-watch: SOAK_WINDOW must be positive: $window" >&2
	exit 2
fi

from_ts="$(jq -rn --argjson secs "$window_secs" 'now - $secs | floor | todateiso8601')"
now_ts="$(jq -rn 'now | floor | todateiso8601')"

api_get() {
	local path="$1"
	curl -fsS --max-time 15 -H "Authorization: Bearer ${REMORA_TOKEN}" "${base_url}${path}"
}

health_json="$(api_get "/api/health")"
stats_json="$(api_get "/api/stats?from=${from_ts}")"
providers_json="$(api_get "/api/stats?group_by=provider&groups_only=true&from=${from_ts}")"
cooling_json="$(api_get "/api/cooling")"
quota_json="$(api_get "/api/quota")"

health_status="$(jq -r '.status // "unknown"' <<<"$health_json")"
health_components="$(jq -r '(.engines // {}) | to_entries | sort_by(.key) | map("\(.key)=\(.value)") | join(", ") | if . == "" then "none" else . end' <<<"$health_json")"
health_state="ok"
if [ "$health_status" != "ok" ] || jq -e '(.engines // {}) | to_entries | any(.value != "ok")' >/dev/null <<<"$health_json"; then
	health_state="WARN"
fi

restarts_val="skipped (REMORA_CONTAINER unset)"
restarts_state="skip"
memory_val="skipped (REMORA_CONTAINER unset)"
memory_state="skip"
if [ -n "${REMORA_CONTAINER:-}" ]; then
	if ! command -v docker >/dev/null 2>&1; then
		echo "soak-watch: REMORA_CONTAINER is set but docker is not installed" >&2
		exit 2
	fi
	restarts_count="$(docker logs --since "$docker_since" "$REMORA_CONTAINER" 2>&1 | grep -c 'engine down, restarting' || true)"
	restarts_val="$restarts_count"
	if [ "$restarts_count" -eq 0 ]; then
		restarts_state="ok"
	else
		restarts_state="WARN"
	fi
	memory_val="$(docker stats --no-stream --format '{{.MemUsage}} ({{.MemPerc}})' "$REMORA_CONTAINER")"
	memory_state="ok"
fi

stats_req="$(jq -r '.summary.requests // 0' <<<"$stats_json")"
stats_err="$(jq -r '.summary.errors // 0' <<<"$stats_json")"
stats_err_pct="$(jq -r '((.summary.error_rate // 0) * 10000 | round / 100 | tostring) + "%"' <<<"$stats_json")"
cost_actual="$(jq -r '(.summary.actual_cost_usd // 0)' <<<"$stats_json")"
cost_equiv="$(jq -r '(.summary.equivalent_cost_usd // 0)' <<<"$stats_json")"
cost_saving="$(jq -r '(.summary.saving_usd // 0)' <<<"$stats_json")"
unpriced_actual="$(jq -r '(.summary.unpriced.actual // 0)' <<<"$stats_json")"
unpriced_equiv="$(jq -r '(.summary.unpriced.equivalent // 0)' <<<"$stats_json")"

cooling_total="$(jq -r '.total // ((.items // []) | length)' <<<"$cooling_json")"
cooling_targets="$(jq -r '(.items // []) | map("\(.provider)/\(.model) (until \(.until))") | join("; ") | if . == "" then "none" else . end' <<<"$cooling_json")"

balances_summary="$(jq -r '
	(.balances // []) |
	map("\(.provider): $\(.credit_usd) (checked \(.checked_at)" + (if (.error // "") != "" then "; err: \(.error)" else "" end) + ")") |
	join("; ") |
	if . == "" then "none" else . end
' <<<"$quota_json")"

log_bound_val="skipped (SOAK_SUBSCRIPTION_PROVIDER unset)"
log_bound_state="skip"
log_bound_warn=0
if [ -n "${SOAK_SUBSCRIPTION_PROVIDER:-}" ]; then
	encoded_provider="$(jq -rn --arg p "$SOAK_SUBSCRIPTION_PROVIDER" '$p | @uri')"
	log_time="$(curl -fsS --max-time 15 -o /dev/null -w '%{time_total}' -H "Authorization: Bearer ${REMORA_TOKEN}" "${base_url}/api/logs?provider=${encoded_provider}")"
	log_bound_val="${log_time}s (${SOAK_SUBSCRIPTION_PROVIDER})"
	if awk -v t="$log_time" 'BEGIN { exit !(t >= 2.0) }'; then
		log_bound_state="WARN (>= 2s)"
		log_bound_warn=1
	else
		log_bound_state="ok"
	fi
fi

printf '## Soak checkpoint (%s, window %s, from %s)\n\n' "$now_ts" "$window" "$from_ts"
printf '| Watch | Observed | Status |\n'
printf '|---|---|---|\n'
printf '| Health | status=%s; %s | %s |\n' "$health_status" "$health_components" "$health_state"
printf '| Engine restarts | %s | %s |\n' "$restarts_val" "$restarts_state"
printf '| Memory | %s | %s |\n' "$memory_val" "$memory_state"
printf '| Window traffic | requests=%s, errors=%s (%s) | ok |\n' "$stats_req" "$stats_err" "$stats_err_pct"
printf '| Cooling | active=%s; %s | ok |\n' "$cooling_total" "$cooling_targets"
printf '| Cost | actual=$%s, equivalent=$%s, saving=$%s, unpriced=%s/%s | ok |\n' "$cost_actual" "$cost_equiv" "$cost_saving" "$unpriced_actual" "$unpriced_equiv"
printf '| Balances | %s | ok |\n' "$balances_summary"
printf '| Log list bound | %s | %s |\n' "$log_bound_val" "$log_bound_state"

printf '\n### Per-provider stats (window %s)\n\n' "$window"
printf '| Provider | Requests | Errors | Error rate |\n'
printf '|---|---|---|---|\n'
if jq -e '(.groups // []) | length == 0' >/dev/null <<<"$providers_json"; then
	printf '| _none_ | 0 | 0 | 0%% |\n'
else
	jq -r '(.groups // []) | sort_by(.name)[] | "| \(.name) | \(.summary.requests // 0) | \(.summary.errors // 0) | \(((.summary.error_rate // 0) * 10000 | round / 100))% |"' <<<"$providers_json"
fi

if [ "$log_bound_warn" -ne 0 ]; then
	printf 'soak-watch: warning: GET /api/logs?provider=%s took %ss (>= 2s)\n' "$SOAK_SUBSCRIPTION_PROVIDER" "$log_time" >&2
	exit 1
fi
