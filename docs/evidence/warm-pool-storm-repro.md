# Reproduction: the warm pool storm with two control configurations

Date: 2026-12-04. Not kind: an in-process reproduction against a real
Postgres and a fake Kubernetes API.

## What runs

`internal/engine/warmstorm_test.go` (`TestWarmStorm`), at 770ca00 on the
local branch `warm-storm-repro` (on top of c9914f1; the engine and config
code are the same as v0.1.0's). It is committed with the fix (ADR 0005).

- Several engines ("replicas"), each with its own `config.yaml`, informer
  and engine loops, share one fresh Postgres database and one fake API
  server (`k8s.io/client-go/kubernetes/fake`).
- The fake API keeps a deleted pod `Terminating` for 10 seconds, as a
  kubelet would, then removes it. It counts creates and deletes, and the
  peak of pods that exist (terminating included).
- One runtime `r1`, one namespace, `max: 10`; each case runs 60 seconds.

```
docker run -d --name ss-storm-pg -e POSTGRES_PASSWORD=... -p 127.0.0.1:55439:5432 postgres:16
WARMSTORM_PG='postgres://postgres:...@127.0.0.1:55439/postgres?sslmode=disable' WARMSTORM_SECONDS=60 \
  go test -count=1 -run TestWarmStorm -v ./internal/engine
```

Go 1.27.4, linux/amd64.

## Output

```
=== RUN   TestWarmStorm/same_config_x2_(warm_3)
    t= 5s creates=3 deletes=0 pods-in-api=3 peak=3 live-rows=3
    t=60s creates=3 deletes=0 pods-in-api=3 peak=3 live-rows=3
=== RUN   TestWarmStorm/rolling:_old_warm_3_x2_+_new_warm_5_x1
    t= 5s creates=51 deletes=48 pods-in-api=51 peak=51 live-rows=3
    t=15s creates=88 deletes=88 pods-in-api=40 peak=72 live-rows=0
    t=30s creates=88 deletes=88 pods-in-api=0 peak=72 live-rows=0
    t=60s creates=105 deletes=104 pods-in-api=11 peak=72 live-rows=1
=== RUN   TestWarmStorm/rolling:_old_warm_3_x1_+_new_warm_5_x2
    t= 5s creates=48 deletes=43 pods-in-api=48 peak=48 live-rows=5
    t=15s creates=200 deletes=195 pods-in-api=157 peak=157 live-rows=5
    t=30s creates=219 deletes=219 pods-in-api=0 peak=157 live-rows=0
    t=60s creates=230 deletes=229 pods-in-api=11 peak=157 live-rows=1
=== RUN   TestWarmStorm/template_unchanged,_only_max_differs_(warm_3)
    t= 5s creates=114 deletes=111 pods-in-api=114 peak=114 live-rows=3
    t=15s creates=210 deletes=210 pods-in-api=99 peak=150 live-rows=0
    t=30s creates=210 deletes=210 pods-in-api=0 peak=150 live-rows=0
    t=60s creates=231 deletes=230 pods-in-api=15 peak=150 live-rows=1
```

(The `t=15s` and `t=30s` lines of the first case are the same as its
`t=5s` line.)

## Reading it

- One configuration on two replicas: 3 pods, as it should.
- Two configurations: 105 to 231 pods created in 60 seconds, up to 157
  pods existing at once for a runtime whose `max` is 10. An earlier run
  of the same test gave 117 to 227.
- Changing only `max` (the template is the same) storms as hard as
  changing `warm`: every runtime setting is in the pod hash
  (`internal/config/config.go:574-581`).
- `pods-in-api` stays far above `live-rows`: the bound on pods counts
  only rows not `deleting` (`internal/engine/pods.go:136-144`, `187-194`),
  while the deleted pods still exist.
- After about 15 seconds the pool collapses to 0-1 live rows: the
  replicas' namespace health breakers trip on pods they see terminate
  without having deleted them (`pods.go:317`, `346`, `77-81`;
  `internal/kube/failure.go:157`), and placement stops for 30 seconds at a
  time.

ADR 0004 (Recreate, now) and ADR 0005 (the fix) rest on this.

## Cleanup

`docker rm -f ss-storm-pg`; each case used its own database.
