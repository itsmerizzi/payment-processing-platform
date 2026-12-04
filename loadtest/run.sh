#!/usr/bin/env bash
# Runs one load test end to end: brings up a separate compose project (own
# Postgres volume, own ports; `make up` is never touched), creates a merchant,
# samples the system while k6 runs, waits for the backlog to drain, prints a
# summary and tears everything down. Called by `make loadtest`; settings come
# from the environment (see the Makefile and loadtest/README in the report).
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PROJECT=${LOAD_PROJECT:-ppp-load}
SCENARIO=${SCENARIO:-constant}
RATE=${RATE:-20}
DURATION=${DURATION:-60}
WORKERS=${WORKERS:-1}
K6_IMAGE=${K6_IMAGE:?K6_IMAGE is required}
DRAIN_MAX=${DRAIN_MAX:-180}
NAME=${NAME:-$SCENARIO-r$RATE-w$WORKERS-$(date +%H%M%S)}
OUT="$ROOT/.tmp/loadtest/$NAME"
SAMPLE_EVERY=5

export API_PORT=28080 POSTGRES_PORT=25433 SQS_PORT=29324 PROMETHEUS_PORT=29090
export PROVIDER_LATENCY=${PROVIDER_LATENCY:-200ms} LOG_LEVEL=${LOG_LEVEL:-warn}
export WEBHOOK_SECRETS=load=load-secret
# Not exported by default: OUTBOX_BATCH_SIZE, OUTBOX_POLL_INTERVAL, WEBHOOK_BATCH_SIZE,
# etc. are read by docker-compose.yml from the environment when set.

C="docker compose -p $PROJECT --profile observability"
PSQL="$C exec -T postgres psql -U payments -d payments -tA"
SQS="http://localhost:$SQS_PORT/000000000000/payments"
mkdir -p "$OUT"

prom() { # instant query -> first value
	curl -s --data-urlencode "query=$1" "http://localhost:$PROMETHEUS_PORT/api/v1/query" |
		sed -n 's/.*"value":\[[^,]*,"\([^"]*\)"\].*/\1/p'
}

queue() { # visible and in-flight messages of the payments queue
	curl -s "$SQS?Action=GetQueueAttributes&AttributeName.1=All" | tr -d '\n' |
		grep -oE "<Name>ApproximateNumberOfMessages(NotVisible)?</Name>[[:space:]]*<Value>[0-9]+" |
		sed -E "s/<Name>([A-Za-z]+)<\/Name>.*<Value>/\1 /" | sort | awk "{print \$2}" | paste -sd" " -
}

sampler() {
	printf 't,outbox_pending,webhook_pending,queue_visible,queue_inflight,pg_conns,pg_active\n' >"$OUT/samples.csv"
	local start=$1
	while true; do
		local q
		q=$(queue)
		printf '%s,%s,%s,%s,%s,%s,%s\n' "$(($(date +%s) - start))" \
			"$(prom 'sum(outbox_pending_events)')" "$(prom 'sum(webhook_deliveries_pending)')" \
			"${q% *}" "${q#* }" \
			"$($PSQL -c "select count(*) from pg_stat_activity where datname='payments'")" \
			"$($PSQL -c "select count(*) from pg_stat_activity where datname='payments' and state='active'")" \
			>>"$OUT/samples.csv"
		docker stats --no-stream --format "$(($(date +%s) - start)) {{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}" \
			$($C ps -q) >>"$OUT/docker-stats.txt" 2>/dev/null
		sleep "$SAMPLE_EVERY"
	done
}

SAMPLER_PID=
cleanup() {
	[ -n "$SAMPLER_PID" ] && kill "$SAMPLER_PID" 2>/dev/null
	$C down -v --remove-orphans >/dev/null 2>&1
	echo "environment $PROJECT removed; results in $OUT"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

echo "== $NAME: scenario=$SCENARIO rate=$RATE/s duration=${DURATION}s workers=$WORKERS provider_latency=$PROVIDER_LATENCY"
$C up -d --build --wait --scale "worker=$WORKERS" || { $C logs --no-color --tail=50; exit 1; }

key=$($C run --rm -T --no-deps api admin create-merchant --name load --webhook-secret load-secret 2>/dev/null | sed -n 's/^api_key: //p')
[ -n "$key" ] || { echo "could not create the merchant"; exit 1; }

start=$(date +%s)
sampler "$start" &
SAMPLER_PID=$!

docker run --rm --user "$(id -u)" --network "${PROJECT}_default" \
	-v "$ROOT/loadtest:/scripts:ro" -v "$OUT:/out" \
	-e API_KEY="$key" -e API_URL=http://api:8080 -e CALLBACK_URL="${CALLBACK_URL-http://webhook-receiver:9000/webhooks}" \
	-e SCENARIO="$SCENARIO" -e RATE="$RATE" -e DURATION="$DURATION" -e RUN_ID="$NAME" \
	-e MAX_VUS -e PROBE_RATE -e P95_MS -e E2E_P95_S \
	"$K6_IMAGE" run --quiet --summary-export=/out/k6-summary.json /scripts/payments.js 2>&1 | tee "$OUT/k6.txt"
k6_rc=${PIPESTATUS[0]}
load_end=$(date +%s)

# Time for the backlog (outbox, queue, worker) to drain after the load stops.
drained=-1
while [ $(($(date +%s) - load_end)) -lt "$DRAIN_MAX" ]; do
	pending=$($PSQL -c "select count(*) from payments where status='PENDING'")
	if [ "$pending" = 0 ]; then drained=$(($(date +%s) - load_end)); break; fi
	sleep 2
done

win=$(($(date +%s) - start))
{
	echo "== summary $NAME (k6 exit code $k6_rc)"
	echo "payments by status:"; $PSQL -c "select status, count(*) from payments group by 1 order by 1"
	echo "backlog drain after the load ended: ${drained}s (-1 = not drained in ${DRAIN_MAX}s)"
	echo "max outbox_pending_events: $(prom "max_over_time(sum(outbox_pending_events)[${win}s:5s])")"
	echo "max webhook_deliveries_pending: $(prom "max_over_time(sum(webhook_deliveries_pending)[${win}s:5s])")"
	echo "processed payments/s (approved+declined, whole run): $(prom "sum(increase(worker_messages_processed_total{result=~\"approved|declined\"}[${win}s]))/${win}")"
	echo "outbox published/s (whole run): $(prom "sum(increase(outbox_events_published_total[${win}s]))/${win}")"
	echo "POST p95 on the API (s): $(prom "histogram_quantile(0.95, sum by (le) (increase(http_request_duration_seconds_bucket{method=\"POST\"}[${win}s])))")"
	echo "provider call avg (s): $(prom "sum(increase(worker_provider_call_duration_seconds_sum[${win}s]))/sum(increase(worker_provider_call_duration_seconds_count[${win}s]))")"
	echo "max pg connections / active: $(sort -t, -k6 -n "$OUT/samples.csv" | tail -1 | cut -d, -f6) / $(sort -t, -k7 -n "$OUT/samples.csv" | tail -1 | cut -d, -f7)"
	echo "max CPU% per container (docker stats):"
	sed -n 's/^[0-9]* \(.*\) cpu=\([0-9.]*\)%.*/\2 \1/p' "$OUT/docker-stats.txt" | sort -k2,2 -k1,1nr | awk '!seen[$2]++ {print "  " $2 " " $1 "%"}'
} | tee "$OUT/summary.txt"

exit "$k6_rc"
