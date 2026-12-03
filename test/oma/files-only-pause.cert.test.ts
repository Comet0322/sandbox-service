// OMA's certification test 2 ("pauses, resumes, snapshots and restores")
// expects a pause to keep processes, which only Docker and Fast Sandbox do;
// with OPENSANDBOX_RUNTIME=kubernetes the adapter refuses suspend({kind:
// "memory"}). This is the same flow for a server whose pause keeps files:
// suspend in place, resume, suspend and attach by handle, checkpoint and
// restore into a new runtime. run.sh copies it next to OMA's own test.
import { randomUUID } from "node:crypto";
import { expect, it } from "vitest";
import { SandboxManager } from "@alibaba-group/opensandbox";
import { sandboxProvider, type OpenSandbox } from "../src/index";

it("pauses keeping files, attaches, snapshots and restores", async () => {
  const ctx = { sessionId: `files-certification-${randomUUID()}`, workdir: "/workspace" };
  const marker = `FILES_PAUSE_${randomUUID()}`;
  const binary = Uint8Array.of(0, 255, 1, 0, 10, 13, 194, 169);
  const manager = SandboxManager.create({ connectionConfig: {
    domain: process.env.OPENSANDBOX_DOMAIN,
    protocol: process.env.OPENSANDBOX_PROTOCOL === "https" ? "https" : "http",
    apiKey: process.env.OPENSANDBOX_API_KEY ?? process.env.OPEN_SANDBOX_API_KEY,
    disableMetrics: true,
  } });
  const owned: OpenSandbox[] = [];
  const snapshots: string[] = [];
  try {
    const original = await sandboxProvider.create(ctx, process.env);
    owned.push(original);
    await original.writeFile("/workspace/state.txt", marker);
    await original.writeFileBytes("/workspace/state.bin", binary);

    const paused = await original.suspend({ kind: "filesystem" });
    expect(paused).toMatchObject({ provider: "opensandbox", scope: "runtime", checkpointId: original.id });
    expect(await original.status()).toBe("suspended");
    expect((await manager.getSandboxInfo(original.id)).status.state).toBe("Paused");
    await original.resume(paused);
    expect(await original.status()).toBe("running");
    expect(await original.readFile("/workspace/state.txt")).toBe(marker);
    expect(await original.readFileBytes("/workspace/state.bin")).toEqual(binary);
    expect(await original.exec("printf after-resume")).toBe("after-resume");

    await original.suspend({ kind: "filesystem" });
    const attached = await sandboxProvider.resume(original.runtimeHandle(), ctx, process.env);
    owned.push(attached);
    expect(await attached.status()).toBe("running");
    expect(await attached.readFile("/workspace/state.txt")).toBe(marker);

    await attached.writeFile("/workspace/snapshot.txt", `${marker}-snapshot`);
    const checkpoint = await attached.checkpoint({ kind: "filesystem", name: `files-cert-${randomUUID().slice(0, 8)}` });
    snapshots.push(checkpoint.checkpointId);
    expect(checkpoint).toMatchObject({ provider: "opensandbox", scope: "portable", kind: "filesystem", sourceRuntimeId: original.id });
    expect((await manager.getSnapshot(checkpoint.checkpointId)).status.state).toBe("Ready");
    await attached.writeFile("/workspace/snapshot.txt", "changed-after-snapshot");
    const restored = await sandboxProvider.restore(checkpoint, ctx, process.env);
    owned.push(restored);
    expect(restored.id).not.toBe(original.id);
    expect(await restored.readFile("/workspace/snapshot.txt")).toBe(`${marker}-snapshot`);
    expect(await restored.readFileBytes("/workspace/state.bin")).toEqual(binary);
    expect(await restored.exec("printf restored-ok")).toBe("restored-ok");
  } finally {
    for (const sandbox of owned.reverse()) await sandbox.destroy().catch(() => undefined);
    for (const id of snapshots) await manager.deleteSnapshot(id).catch(() => undefined);
    await manager.close();
  }
}, 600_000);
