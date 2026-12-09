package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func (e *Engine) sidecarTicket(sb *store.Sandbox, namespace, name string) string {
	if pod := e.kc.Get(namespace, name); pod != nil && pod.Labels[kube.SnapshotExecdLabel] == "true" {
		return e.keys.SnapshotExecd(sb.ID, sb.Generation)
	}
	return e.keys.Execd(sb.ID, sb.Generation)
}

func snapshotFile() string { return "/tmp/snapshot-" + secret.RandomID(16) + ".tar.zst" }

func (e *Engine) snapshotTransfer(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	select {
	case e.transfers <- struct{}{}:
		return ctx, func() { cancel(); <-e.transfers }, nil
	case <-ctx.Done():
		cancel()
		return nil, nil, ctx.Err()
	}
}

func (e *Engine) removeSnapshotFile(ctx context.Context, base, ticket, file string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = e.ex.Run(ctx, base, ticket, `rm -f -- "$SNAPSHOT_FILE"`, map[string]string{"SNAPSHOT_FILE": file}, time.Second)
}

func (e *Engine) uploadSnapshot(ctx context.Context, base, ticket, file, key string, result *snapResult) error {
	data, err := e.ex.Download(ctx, base, ticket, file)
	if err != nil {
		return errors.New("could not read the archive from execd")
	}
	defer data.Close()
	digest := sha256.New()
	if err := e.obj.Put(ctx, key, io.TeeReader(io.LimitReader(data, result.Size), digest), result.Size); err != nil {
		return errors.New("could not upload the snapshot archive")
	}
	if n, err := io.Copy(io.Discard, io.LimitReader(data, 1)); err != nil || n != 0 ||
		hex.EncodeToString(digest.Sum(nil)) != result.SHA256 {
		return errors.New("archive does not match execd's snapshot size and checksum")
	}
	return nil
}

// A Pod is allocated once. Its sidecar's private /tmp records the restore
// across controller restarts. A claim without completion means the volume
// can contain partially restored files and the caller must discard the Pod.
const restoreStatus = `if [ -f /tmp/restore-complete ] && [ "$(cat /tmp/restore-complete)" = "$SNAPSHOT_SHA" ]; then
  echo complete
elif [ ! -e /tmp/restore-started ]; then
  echo fresh
else
  echo incomplete
fi`

const restoreFromFile = `set -eu
mkdir /tmp/restore-started
[ "$(stat -c %s "$SNAPSHOT_FILE")" = "$SNAPSHOT_SIZE" ]
actual=$(sha256sum "$SNAPSHOT_FILE")
[ "${actual%% *}" = "$SNAPSHOT_SHA" ]
snapshot-restore "$SNAPSHOT_FILE" "$SNAPSHOT_DIR" "$MAX_EXPANDED"
printf '%s\n' "$SNAPSHOT_SHA" > /tmp/restore-started/complete
mv /tmp/restore-started/complete /tmp/restore-complete
`

func (e *Engine) restoreThroughExecd(parent context.Context, sb *store.Sandbox, p *store.Pod, rt *config.Runtime, sn *store.Snapshot, deadline time.Time) error {
	if sn.Size == nil || *sn.Size <= 0 || *sn.Size > rt.MaxBytes {
		return errors.New("snapshot size is outside the runtime limit")
	}
	if _, err := hex.DecodeString(sn.SHA256); err != nil || len(sn.SHA256) != 64 {
		return errors.New("snapshot has an invalid checksum")
	}
	if !e.PodLive(p.Namespace, p.Name, p.IP) || p.Generation != sb.Generation {
		return errors.New("restore pod is not live at its recorded address")
	}
	ctx, cancel, err := e.snapshotTransfer(parent, time.Until(deadline))
	if err != nil {
		return err
	}
	defer cancel()
	if err := e.bindSidecar(ctx, sb, p, rt, nil); err != nil {
		return errors.New("could not bind internal execd for restore")
	}
	base, ticket, file := e.serviceBase(rt, p.IP), e.sidecarTicket(sb, p.Namespace, p.Name), snapshotFile()
	env := map[string]string{
		"SNAPSHOT_FILE": file, "SNAPSHOT_DIR": rt.SnapshotMount, "SNAPSHOT_SHA": sn.SHA256,
		"SNAPSHOT_SIZE": strconv.FormatInt(*sn.Size, 10),
		"MAX_EXPANDED":  strconv.FormatInt(min(rt.MaxBytes, 1<<30)*8, 10),
	}
	status, err := e.ex.Run(ctx, base, ticket, restoreStatus, env, 5*time.Second)
	if err != nil || status.ExitCode != 0 {
		return errors.New("could not check restore progress")
	}
	switch strings.TrimSpace(status.Stdout) {
	case "complete":
		return nil
	case "fresh":
	default:
		return errors.New("pod has an incomplete restore")
	}

	data, err := e.obj.Open(ctx, sn.ObjectKey)
	if err != nil {
		return errors.New("could not open the snapshot archive")
	}
	defer data.Close()
	defer e.removeSnapshotFile(ctx, base, ticket, file)
	if err := e.ex.Upload(ctx, base, ticket, file, io.LimitReader(data, *sn.Size+1)); err != nil {
		return errors.New("could not transfer the snapshot archive to execd")
	}
	res, err := e.ex.Run(ctx, base, ticket, restoreFromFile, env, time.Until(deadline))
	if err != nil || res.ExitCode != 0 {
		return errors.New("execd could not verify or extract the snapshot archive")
	}
	return nil
}
