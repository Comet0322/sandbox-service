"""OpenSandbox's Python SDK against this service: every lifecycle call the
service implements, through the SDK's own models, so a response the SDK
cannot parse fails here.

Two modes (SDK_MODE):
  kind  the service in kind (test/sdk/run.sh sets everything up); calls
        wait for real state changes and check the sandbox works.
  fake  fake_server.py replaying the responses the service's own code
        renders (internal/api TestWriteSDKFixtures); for CI.

Environment: SDK_DOMAIN (host:port of the API), SDK_ACCESS (file holding
the client's API key), SDK_IMAGE (the runtime's image), SDK_RUNTIME.
"""

import os
import sys
import time
from datetime import timedelta
from pathlib import Path

from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.models.sandboxes import SandboxFilter, SnapshotFilter
from opensandbox.sync.manager import SandboxManagerSync
from opensandbox.sync.sandbox import SandboxSync

MODE = os.environ.get("SDK_MODE", "kind")
REAL = MODE == "kind"


def step(name: str, value: object) -> None:
    print(f"ok   {name}: {value}", flush=True)


def wait_state(manager: SandboxManagerSync, sid: str, want: str, within: float = 180) -> None:
    if not REAL:
        return
    deadline = time.time() + within
    state = ""
    while time.time() < deadline:
        state = manager.get_sandbox_info(sid).status.state
        if state.lower() == want.lower():
            return
        time.sleep(1)
    raise AssertionError(f"sandbox {sid} is {state}, not {want}, after {within}s")


def main() -> int:
    access = Path(os.environ["SDK_ACCESS"]).read_text().strip()
    config = ConnectionConfigSync(
        domain=os.environ["SDK_DOMAIN"], api_key=access, request_timeout=timedelta(seconds=60)
    )
    runtime = os.environ.get("SDK_RUNTIME", "generic")
    manager = SandboxManagerSync.create(config)

    # create: the call whose response SDK 1.3.0 could not parse (a number in
    # extensions); the sandbox was created and its id lost.
    sandbox = SandboxSync.create(
        os.environ.get("SDK_IMAGE", "busybox:1.37.0"),
        metadata={"sdk": "python"},
        extensions={"runtime": runtime},
        connection_config=config,
        timeout=timedelta(minutes=30),
        ready_timeout=timedelta(seconds=120),
        skip_health_check=not REAL,
    )
    sid = sandbox.id
    assert sid, "create returned no id"
    step("create", sid)
    try:
        info = sandbox.get_info()
        assert info.id == sid and (info.metadata.get("sdk") == "python" or not REAL), info
        assert all(isinstance(v, str) for v in (info.extensions or {}).values()), info.extensions
        step("get", f"{info.status.state} extensions={sorted((info.extensions or {}).keys())}")

        page = manager.list_sandbox_infos(SandboxFilter(metadata={"sdk": "python"}))
        assert any(s.id == sid for s in page.sandbox_infos), "list misses the sandbox"
        step("list", f"{len(page.sandbox_infos)} item(s)")

        patched = manager.patch_sandbox_metadata(sid, {"phase": "contract"})
        assert patched.metadata.get("phase") == "contract" or not REAL, patched.metadata
        step("patch metadata", patched.metadata)

        ep = sandbox.get_endpoint(44772)
        assert ep.endpoint and ep.headers, ep
        step("endpoint", f"{ep.endpoint} headers={sorted(ep.headers)}")

        renewed = manager.renew_sandbox(sid, timedelta(minutes=45))
        step("renew", renewed.expires_at)

        snap = manager.create_snapshot(sid, name="sdk-python")
        assert snap.id and snap.sandbox_id == sid, snap
        step("snapshot create", f"{snap.id} {snap.status.state}")
        deadline = time.time() + 180
        got = manager.get_snapshot(snap.id)
        while REAL and got.status.state != "Ready" and time.time() < deadline:
            assert got.status.state != "Failed", got.status
            time.sleep(1)
            got = manager.get_snapshot(snap.id)
        step("snapshot get", got.status.state)
        snaps = manager.list_snapshots(SnapshotFilter(sandbox_id=sid))
        assert any(s.id == snap.id for s in snaps.snapshot_infos), "list misses the snapshot"
        step("snapshot list", f"{len(snaps.snapshot_infos)} item(s)")

        manager.pause_sandbox(sid)
        wait_state(manager, sid, "Paused")
        step("pause", manager.get_sandbox_info(sid).status.state)
        manager.resume_sandbox(sid)
        wait_state(manager, sid, "Running")
        step("resume", manager.get_sandbox_info(sid).status.state)

        manager.delete_snapshot(snap.id)
        step("snapshot delete", snap.id)
    finally:
        manager.kill_sandbox(sid)
        step("delete", sid)
        manager.close()
    print(f"PASS python SDK contract ({MODE})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
