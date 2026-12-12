# Double buffering for isolated Buildbarn actions on macOS

**RFC v2.1 · Draft for design review · 12 December 2026**

**Decision requested** Approve Stage A for `bb_worker` and `bb_runner` with the existing scheduler. The worker manages two persistent APFS workspaces. The runner must confirm that the previous command and its writers have stopped before the worker collects outputs. Stage B adds an optional scheduler hint for preparing the next input tree.

**Implementation note** The [Linux experiment](linux-isolated-abseil.md) tests background deletion with private input copies and an isolated runner. Two native directories allow deletion to overlap with execution. A sector allocator can instead reset one range in constant time after its handles close. These are independent choices. The Linux experiment does not validate APFS or the macOS isolation design.

## 1. Design decision

While a command runs in workspace A, the worker cleans the previous generation of B and prepares the inputs for the next eligible action in B. After the current result is safe and the scheduler assigns the next action, the worker switches to B. A becomes the maintenance workspace. Both workspaces stay on mounted storage for the lifetime of the worker.

The goal is to **hide cleanup and input preparation behind useful execution**, while keeping ordinary file operations on native APFS. The design accepts bounded extra storage and speculative I/O. It preserves one scheduler-visible execution slot, one running command tree and at most one speculative input tree per slot.

The reported NFSv4.1 penalty is about 50% relative to native storage. Its exact definition and workload still need measurement. No macOS benchmark has verified this proposal. Measure both worker throughput and the time to finish a real build.

### Who owns each operation

In the current implementation, both services see the build directory. The worker creates and reclaims each action directory. The runner resolves paths relative to its configured view of that directory and controls the processes that use it.

| Component | Current upstream behavior | Proposed change |
|---|---|---|
| `bb_worker` | [Creates the directory provider](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/cmd/bb_worker/main.go#L425-L489), [prepares inputs and temporary directories](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/local_build_executor.go#L159-L270), invokes the runner and uploads outputs. [Closing the shared directory](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/shared_build_directory_creator.go#L110-L121) removes the action subtree. | Own the A/B leases, issue one execution permit, validate runner completion, flush uploads and reclaim retired generations asynchronously. |
| `bb_runner` | [Resolves paths, opens logs and waits for the command](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/runner/local_runner.go#L138-L241). Optional [runner cleaners](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/cmd/bb_runner/main.go#L94-L139) handle matching processes, configured temporary directories and a custom cleanup command. | Enforce the bank identity, supervise the command tree and return an explicit completion record for the exact lease. Keep worker-owned trees out of runner cleanup. |
| `bb_scheduler` | Assigns one foreground action per worker identity. | Unchanged in Stage A. Stage B can suggest one future input root without authorizing execution. |

The two cleanup paths serve different purposes. Configure runner cleanup only for resources exclusive to that runner. Never point `cleanTemporaryDirectories`, a custom cleanup command or a shared idle cleaner at either bank, its parent or a temporary path used by another active runner. The worker owns deletion of the per-action `tmp/` directory along with the rest of the tree.

### What changes from v1

| Decision | Version 2 |
|---|---|
| Lifetime | Allocate A and B at provisioning. No per-action image creation, mount, detach or volume format. |
| Reset | Revoke access, delete the retired generation in the background, verify emptiness, then reuse the workspace. |
| Reuse | Clone immutable input files from a private cache. Different input roots can reuse the same files. |
| Scheduling | Accept one optional input hint while busy. Only a normal execution assignment authorizes a command. |
| Deferred work | Per-action disk images, exact-root image templates and a custom block driver are outside the initial implementation. |

## 2. Two workspaces per execution slot

A **slot** is one existing Buildbarn worker identity with capacity for one executing action. A **bank** is one of its two reusable storage areas. A **generation** identifies a single use of a bank, including an abandoned preparation. This is the two-block design at the filesystem level.

```text
             bb_scheduler
       one assignment + optional hint
                    |
          bb_worker / slot 07
       one execution permit, one controller
            /                    \
     Bank A, UID A            Bank B, UID B
     run action 2             clean action 1
     upload results           prepare action 3
            \                    /
           private input file cache
                    |
               authorized CAS
```

The first implementation uses two permanent, access-controlled directories and a worker-owned cache **on the same APFS volume**. This permits per-file copy-on-write clones with `clonefileat`. A deployment that needs filesystem quotas can use two independently provisioned, permanently mounted APFS volumes. A clone cannot cross volumes. Budget a local cache per volume or measure the cost of copying inputs. Separate volumes still need access controls.

The existing [virtual FilePool](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/filesystem/pool/block_device_backed_file_pool.go) allocates sectors for mutable files. Using two such pools would keep NFS on the application I/O path. The AC and CAS blob allocators also have different lifetime rules from a mounted filesystem. Never reset a sector allocator, truncate a backing file or overwrite live APFS blocks beneath a mount. Only filesystem operations may reclaim files in this design.

### Host layout

```text
/private/bb/cache/<domain>/           worker only, immutable input files
/private/bb/control/                  worker only, journal and runner sockets
/private/bb/s07/a/                    trusted parent, dedicated ACL for A
    <attempt-path>/
        root/                         inputs and declared outputs
        tmp/  home/  server_logs/
        stdout  stderr
/private/bb/s07/b/                    trusted parent, dedicated ACL for B
    <attempt-path>/                   created only after verified cleanup
```

Keep a random lease ID and monotonically increasing generation outside the action-visible path. Preserve short deterministic paths where possible. Test whether the A/B prefix affects debug symbols, dependency files, Swift modules or cache keys. Use supported compiler path remapping or reject the workload if output equivalence cannot be established.

## 3. Schedule and critical path

In steady state the other bank holds the result of the **previous** turn. Cleaning that bank must finish before the worker writes the next input tree into it. These two background stages run sequentially on that bank and overlap the foreground turn on its sibling.

| Turn | Bank A | Bank B |
|---|---|---|
| Startup | Prepare action 1 after assignment | Clean and available |
| 1 | Run 1, quiesce, upload and flush | Prepare 2 when a hint arrives |
| 2 | Clean 1, then prepare 3 | Run 2, quiesce, upload and flush |
| 3 | Run 3, quiesce, upload and flush | Clean 2, then prepare 4 |
| Drain | Retire 3 and verify clean | Discard unassigned preparation, then clean |

**Illustrative timing.** During turn 2, B spends 500 ms executing and 50 ms quiescing and uploading. A spends 150 ms cleaning action 1 and 100 ms preparing action 3. With an early correct hint, A is ready at 250 ms, leaving 300 ms of margin. Without overlap the same work takes 800 ms. The ideal steady-state interval is 550 ms, a 31.25% reduction in interval or about 45% more completions per unit time. These are arithmetic examples, with no measured speedup implied.

```text
Time in ms      0           150     250                    500   550
B foreground    |-------------- run 2 ----------------------|--U--|
A background    |-- clean 1 --|--P3--|------ staged 3 ------------|
                                                             switch
```

Let F be the time from the start of the current turn to the next valid assignment, including execution, quiescence, upload, flush and scheduler handoff. Let C be the time to reclaim the other bank, H the arrival time of a usable hint relative to turn start, P the next input materialization time, and D any mandatory final validation and command setup after assignment. All times use the same origin. On a correct hint, assuming a ready cleanup job at time zero and no resource contention, the model is

```text
staged_at        = max(C, H) + P
exposed_wait     = max(0, staged_at - F)
start_interval   = F + exposed_wait + D
cleanup_only     = max(F, C) + P + D
serial_reference = F + C + P + D
```

If the hint arrives at 520 ms in the example, 70 ms of preparation remain exposed. On a wrong hint, include cancellation, writer shutdown, reclamation and a fresh preparation. An independent ready bank can be used sooner if it passes the same checks. Measure these cases separately. The first action pays startup costs and the final cleanup still consumes host resources. Dependent actions may only become runnable after the preceding outputs reach CAS. Such chains offer little lookahead.

## 4. Scheduler and worker contract

### Stage A · Worker and runner changes with the existing scheduler

Keep one [BuildClient](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/build_client.go) per slot. Alternate clean banks locally. Require the runner completion record in Section 5 before opening outputs. After the worker finishes or safely aborts storage I/O, durably record retirement and enqueue the bank for cleanup. The next assigned action starts materializing in the other clean bank while the retired bank is reclaimed. This hides cleanup only. No scheduler change is needed.

### Stage B · One nonbinding preparation hint

The current [Synchronize protocol](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/remoteworker/remoteworker.proto) reports one current action and one desired state per worker identity. `BuildClient.startExecution` stops the previous execution. Sending a second `DesiredState.Executing` can therefore cancel the foreground action. Advertising a second worker would overstate execution capacity.

Stage B extends the internal worker–scheduler protocol with an optional, capability-negotiated hint. Public REv2 stays unchanged. Stage B reuses the Stage A runner contract. The following field sketch is a proposal.

```text
SynchronizeRequest
    lookahead_capacity       0 or 1
    hint_status              hint ID, preparing / staged / dropped

SynchronizeResponse
    desired_state            existing foreground assignment semantics
    preparation_update       absent / offer / revoke

Offer
    hint_id, validity_duration
    instance_name_suffix, digest_function, input_root_digest
```

Only send input identity for a root that the authenticated worker may read under the current platform, instance, trust and retention policy. Use the same instance patching and digest validation as a real assignment. Apply the existing eligibility and fairness rules without mutating the queue. An advisory hint can arrive alongside the foreground assignment or on a later busy synchronization. The scheduler retains the association between the hint and eligible queued work. Skip sensitive or non-cacheable work by default. Offers contain no command, environment, runner credentials or execution permission.

1. When a slot enters Running with maintenance capacity and no hint, request one through an early synchronization. Bound request rate. Do not rely on a periodic interval longer than the command. A hint may wait in memory while cleanup finishes.
2. The [scheduler queue](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/scheduler/in_memory_build_queue.go) selects an eligible queued candidate without dequeuing it, charging execution capacity, changing client-visible state or bypassing priority. Prefer real dispatch to an idle worker over issuing a hint. Suppress duplicate speculation on the same queued work. If a safe, cheap candidate cannot be found, omit the hint. Do not speculatively stage dependent work whose inputs are still being produced.
3. Track at most one hint per slot. Coalesce identical offers. Use locally bounded monotonic expiry, explicit revocation on cancellation or reassignment, and best-effort status reporting. Missing updates do not extend expiry. A restart invalidates all hints. Do not block normal Synchronize responses on disk work.
4. Materialize only the REv2 input root. The preparation job has its own cancellation context, independent of the current command. No subprocess, command lookup, output creation, billing, AC publication or execution timeout begins on a hint.
5. On the next ordinary assignment, reauthorize the request and compare the full materialization key. Atomically claim a matching staged root or transfer an in-progress job to the assigned action with bounded waiting. Only now create command-specific output parents and private writable directories. Start the execution timeout at the usual runner call.
6. On mismatch, revoke the hint, join its writers and retire the stale tree. Give assigned work priority on the first verified clean bank. A speculative CAS failure is a dropped hint. Retry through normal input handling after assignment before reporting an action failure.

A hint never reserves the queue entry. Another worker may take it, a higher-priority job may arrive, or all clients may cancel. A hint revoked before claim cannot be promoted. Once claimed, normal assignment cancellation controls the action. Serialize claim, expiry and revocation under the slot controller. On drain, discard speculation and stop requesting hints. With an older scheduler, a compatible worker and runner can still use Stage A. Legacy workers retain their original execution path.

**Why start with hints?** A hard reservation can strand runnable work behind a slow command. Measure hint precision, waste and queue latency before considering bounded reservations. Do not add a reservation protocol in this design.

## 5. Lifecycle, isolation and recovery

### Bank state machine

```text
Normal use
  CLEAN -> PREPARING -> STAGED -> CLAIMED -> RUNNING
  RUNNING -> QUIESCING -> UPLOADING -> FLUSHING -> RETIRED
  RETIRED -> CLEANING -> CLEAN

Discard before launch
  PREPARING / STAGED / CLAIMED -> stop and join writers -> RETIRED

Any uncertain ownership, liveness or cleanup result -> QUARANTINED
```

For direct assignments, prepare under assignment ownership and claim immediately when ready. During promotion of a partial match, keep the bank in PREPARING until every writer has finished. Transfer cancellation ownership without restarting the writers. A canceled claim that never launched a command retires after all I/O stops. A launched command always passes through quiescence, even on timeout or lost RPC. Keep an execution permit across foreground processing through the upload barrier. This RFC intentionally leaves overlapping two commands or overlapping one command with another action's output upload out of scope.

The controller owns both banks and their state transitions. Every asynchronous completion carries the slot, bank, generation and lease ID. Runner completions also carry the runner epoch. Reject stale callbacks. A generation check protects control decisions. It cannot revoke an open file descriptor or stop a stale writer. Join all tasks and close all handles before recycling a generation. Never allow two cleaners to operate on the same bank.

### Runner completion and workspace reuse

**Current gap.** The [Run response](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/runner/runner.proto#L106-L113) reports the exit code and resource usage. Waiting for the direct child does not establish that all descendants stopped. The optional [process cleaner](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/cleaner/process_table_cleaner.go#L9-L25) takes one process snapshot. The [Unix signal helper](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/cleaner/process_table_cleaner_unix.go#L12-L20) tolerates permission errors and missing processes. The cleaner does not wait for all matching processes to exit. The [local executor](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/local_build_executor.go#L309-L358) can proceed to output collection after a runner error. The new backend must close both gaps.

**Proposed Stage A RPC.** Add a separate internal `RunIsolated` method and keep `Run` for existing backends. Wrap the existing command and relative paths with a worker-generated lease. A runner lacking this method returns `UNIMPLEMENTED` without executing the command. Disable the affected slot. Never retry through legacy `Run`.

```text
LeaseKey             = (slot, bank, generation, lease_id, runner_epoch)
RunIsolatedRequest   = (LeaseKey, RunRequest)
RunIsolatedResponse  = (LeaseKey, RunResponse, quiescence_status)
quiescence_status    = UNSPECIFIED | VERIFIED | UNCERTAIN
```

The runner publishes a fresh epoch and its configured bank and UID in a proposed authenticated readiness handshake. The worker checks that binding before admission. Only the trusted worker can submit leases. The runner accepts one active lease, rejects stale generations and never launches a duplicate request twice. A runner restart invalidates old epochs. Both sides recover from the last durable generation before accepting work.

1. **Runner confirms process shutdown.** Close admission for the lease, wait for the direct child and stop remaining action processes. Recheck the dedicated UID and supervised descendants until termination is confirmed or a separate bounded cleanup deadline expires. Account for reparented children and processes predating a supervisor restart. Never treat a successful signal or an empty snapshot alone as proof. Use a supervisor context that survives cancellation of the command RPC.
2. **Worker authorizes output collection.** Require a successful RPC, an exact lease match and `VERIFIED`. Revoke action access and keep the UID unavailable. A verified nonzero exit is a normal command outcome. Collect stdout, stderr, declared outputs and server logs under the usual REv2 rules.
3. **Worker authorizes deletion.** Wait for storage flush or confirmed cancellation of all storage operations. Close every worker and uploader handle, journal retirement and enqueue cleanup. A bank becomes `CLEAN` only after the cleaner verifies the expected tree was removed. The runner never marks a bank clean.

**Failure policy.** Missing confirmation, a stale response, an uncertain writer, a lost RPC or a cleanup deadline prevents collection and publication of workspace data. Report an infrastructure failure, quarantine the bank and pause the slot pending reconciliation. Do not retry the command locally. A command canceled before dispatch may retire after its preparation jobs stop. Once dispatch is possible, cancellation alone cannot prove the command never started.

**Darwin acceptance criterion.** Demonstrate on the supported Macs how the supervisor tracks process lifetime and prevents writers from escaping through descriptor transfer or a shared service. A dedicated UID and repeated scans provide evidence within the stated trust model. They cannot establish this property against arbitrary host services. If the required scope cannot be verified, keep the backend disabled for that workload.

### Security boundary

The prototype targets one internal CI trust domain per Mac. Trust the OS, worker and runner supervisors. Treat action processes, arguments, input symlinks, environment and output paths as untrusted. Enforce the following rules before enabling concurrent maintenance.

- Provision two dedicated unprivileged action identities per slot, one per bank. Use two fixed-identity runner endpoints behind one worker-side dispatcher. The slot holds the only execution permit. Do not register these endpoints as independent scheduler workers.
- Worker-owned parent directories enforce traversal ACLs. Deny both action UIDs access to the cache, control sockets, journal and sibling bank. Keep the staging bank inaccessible to its own action UID until final claim. Apply and verify permissions before launch. Revoke traversal before retirement.
- Set private HOME, TMPDIR and tool caches after command environment expansion. Scrub supplementary groups, inherited descriptors and host credentials. Do not rely on environment variables alone to contain writes. Audit shared temporary directories, alternate filesystem paths, network services and IPC.
- Quiesce the process tree and verify that no surviving writer can mutate outputs before collection. Restrict output traversal and cleanup to trusted directory handles. Never follow symlinks out of a workspace or cross an unexpected mount. Bound cleanup concurrency and verify that the retired tree is gone before marking the bank clean.
- Never pass a bank to another trust domain. A directory, APFS volume or UID does not isolate a shared kernel or all host-global state. Use disposable VMs or dedicated hosts for hostile tenants. Neither deprecated Seatbelt profiles nor a custom kernel extension are dependencies.

### Recovery and backpressure

Persist generation, lease ID, bank identity and state in a worker-only journal. On restart stop admission, reconcile live runners and verify each configured parent and mount identity. Treat every non-clean generation as dirty. Never resume staged work after restart. Reclaim only after positive proof of quiescence. Quarantine ambiguous banks and fail readiness on an isolation breach.

If both banks are unavailable, wait with cancellation and signal backpressure through worker readiness and idle preference. Never allocate a third workspace. A bank-local cleanup failure may permit explicit single-bank operation after review. A failed isolation check stops the whole slot. If publication has already succeeded, a later cleanup failure is a worker-health event. It cannot retroactively invalidate a reported result.

Reserve disk headroom for two full workspace footprints per slot, outputs, cache and copy-on-write divergence. APFS directory pairs share capacity and provide no independent hard quotas. Throttle speculative CAS traffic and cleanup I/O globally. Foreground uploads and assigned input fetches take priority. Disable hints first under pressure, while preserving enough cleanup capacity to make progress.

## 6. Implementation in Buildbarn

Source baseline is [bb-remote-execution ce0f233](https://github.com/buildbarn/bb-remote-execution/tree/ce0f233e88229952914ac478e71ba6c1598b422d) with [bb-storage c372524](https://github.com/buildbarn/bb-storage/tree/c372524a001a93da478ac546b39c5fd12576f55a). The proposed changes are opt-in. Preserve existing native and virtual behavior.

### Storage and materialization

Build a private immutable input-file cache keyed by authorized domain, instance, digest function, full file digest and executable bit. On a miss use the [direct CAS file fetcher](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/cas/cas_file_fetcher.go) to populate a private temporary file, validate its content and metadata, then atomically publish it. Pin files during cloning and bound cache growth. Cache hits and misses both give the action an independent clone. Never publish an action-owned file into the cache. Use an explicit verified copy path when cloning is unavailable and policy permits it. Never silently substitute shared writable hardlinks.

Reuse the native directory walker's concurrency controls. The materialization key for a **whole staged tree** includes trust domain, resolved instance, digest algorithm, full root hash and size, filesystem case behavior, materializer version, permissions policy and any extra host-provided inputs. Authorize the same key again on claim. A matching filename, shortened hash or action digest alone is insufficient. Verify names, symlinks, timestamps and executable bits. Test Clang header identity and `#pragma once` because cloning identical files creates separate inodes.

### Integration points

| Component | Required change |
|---|---|
| [Worker configuration](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/configuration/bb_worker/bb_worker.proto) and [startup](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/cmd/bb_worker/main.go) | Add an opt-in Darwin backend with two storage roots and two runner endpoints per logical slot. Validate distinct UIDs, parent paths, mount identity, permissions and same-volume clone support. Construct one BuildClient per slot. |
| [BuildDirectoryCreator](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/build_directory_creator.go) | Add a prepared-workspace provider that accepts an input-root key and returns an owned lease. Preserve the existing creator through an adapter. Use a separate lightweight readiness probe. A nil naming digest is valid for real actions. |
| [LocalBuildExecutor](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/local_build_executor.go) | Resolve input identity before workspace selection. Reuse an already populated root without repeating mkdir or merge. Preserve normal command fetch, output-parent creation, timeout and result handling. Validate the completion record before opening any output. Skip all workspace collection on uncertainty. |
| [Native directory](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/naive_build_directory.go) and [shared directory cleanup](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/shared_build_directory_creator.go) | Use the native uploader and clone-backed fetcher. Replace recursive deletion in Close for this backend. Keep both banks outside the existing idle directory cleaner. |
| [Storage flushing](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/storage_flushing_build_executor.go) and [result cache](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/caching_build_executor.go) | Hold a per-execution lease across the flusher. Finish foreground reads, flush and close dependent handles before retirement. Propagate failures before successful AC publication. |
| [Runner](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/runner/local_runner.go) and [runner configuration](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/configuration/bb_runner/bb_runner.proto) | Extend the [runner protocol](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/runner/runner.proto) with isolated execution and readiness methods. Bind each endpoint to one bank and UID, preserve relative paths and use bounded cleanup on success, failure and cancellation. |
| [Worker protocol](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/proto/remoteworker/remoteworker.proto), [BuildClient](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/builder/build_client.go) and [in-memory scheduler](https://github.com/buildbarn/bb-remote-execution/blob/ce0f233e88229952914ac478e71ba6c1598b422d/pkg/scheduler/in_memory_build_queue.go) | Negotiate optional hints, implement a read-only candidate selector, limit duplicate offers, signal revocation and handle mixed versions. Regenerate bindings and update Bazel targets. |

**Release ordering matters.** The current local executor defers directory close inside `Execute`. The storage flusher runs after that method returns. Putting a bank on the cleanup queue from the existing close method could race deferred uploads. Add an outer lease-owning executor immediately outside the flusher and inside result caching. Let directory close release only its local references. The lease owner waits for all other readers, records retirement and enqueues cleanup before returning. On flush failure, preserve error handling and prove all readers have stopped. Quarantine if that cannot be established.

### Controller sketch

```go
// Proposed internal API. Assigned work and speculation share one controller.
type Slot interface {
    Offer(ctx context.Context, hint InputHint) error
    Revoke(hintID string)
    Acquire(ctx context.Context, assignment Assignment) (*Lease, error)
    VerifyCompletion(lease *Lease, completion RunnerCompletion) error
    Retire(ctx context.Context, lease *Lease, barrier UploadBarrier) error
    Drain(ctx context.Context) error
}
```

Keep one owner for state transitions. Perform downloads, runner calls, flushes and tree deletion outside the state lock. Use bounded queues, independent maintenance deadlines and an owned cancellation context per preparation. Stop a revoked writer before scheduling deletion. If the cleanup queue is full, retain the dirty bank and apply backpressure. Do not lose a lease on a failed enqueue. Record the retirement transition durably before acknowledging it. Reconstruct pending cleanup from the journal after a crash.

### Proposed configuration

```json
{
  "doubleBuffered": {
    "cacheDirectoryPath": "/private/bb/cache",
    "slots": [{
      "id": "s07",
      "banks": [
        {"root": "/private/bb/s07/a", "runner": "runner07a", "expectedUid": 7101},
        {"root": "/private/bb/s07/b", "runner": "runner07b", "expectedUid": 7102}
      ]
    }],
    "lookahead": {"enabled": false, "maxPendingPerSlot": 1},
    "maxConcurrentCleanups": 2,
    "maxConcurrentPreparations": 2
  }
}
```

This is an illustrative schema, not a supported configuration. Runner names refer to trusted endpoint definitions. Require the isolated runner handshake even with lookahead disabled. A slot remains capable of running one command tree at a time regardless of how many endpoints it owns.

### Darwin API choices

Use Go and [bb-storage's existing Darwin clonefileat adapter](https://github.com/buildbarn/bb-storage/blob/c372524a001a93da478ac546b39c5fd12576f55a/pkg/filesystem/local_directory_darwin.go) first. Use descriptor-relative operations, reject unsafe paths and validate filesystem identity at startup. Provision optional APFS volumes outside the hot path. No image attachment service is needed.

Use a narrow Darwin-only C adapter via cgo if profiling or an API gap warrants it. Candidates include ACL inspection or a measured comparison of the public macOS `removefile(3)` API with a descriptor-relative Go cleaner. Require equivalent symlink, mount-boundary and cancellation behavior before enabling an alternative. Keep untrusted path parsing out of privileged C code. Verify SDK availability, cleanup of C resources, error translation and Apple Silicon Bazel builds. No private APFS APIs are required.

## 7. Validation and implementation plan

| Step | Deliverable | Exit criterion |
|---|---|---|
| 0. Baseline | Measure current NFSv4.1 and native worker timelines. Replay anonymized queue events using only information available at hint time. | Quantify available overlap, candidate accuracy and short-action overhead by workload. |
| 1. Storage prototype | Two private APFS directories, immutable clone cache, two runner identities and synchronous cleanup. | Synthetic workloads produce equivalent results in A and B. Cross-bank and cache access tests pass on real Macs. Keep production admission disabled. |
| 2a. Runner completion | Implement the isolated RPC, epoch handshake and supervisor checks. Reject incompatible runners at admission. | Race tests cover stale leases, lost replies and duplicate requests. A platform test demonstrates process shutdown within the declared trust model. |
| 2b. Worker lifecycle | Integrate the runner check, lease controller, storage barrier, bounded cleaner and journal. | Stage A works with the existing scheduler. No collection before verification and no deletion before I/O completion. |
| 3. Hint protocol | Capability negotiation, revocation, TTL, non-mutating selection and observer-only mode. | Mixed versions interoperate. Queue accounting, priority, cancellation and assignment behavior remain correct. Measure predictions without touching CAS. |
| 4. Speculative preparation | Enable one input job per slot, keyed promotion, waste accounting and admission controls. | Correct, late, wrong and expired hints pass race tests. A hint alone cannot trigger a command or publish a result. |
| 5. Canary and rollout | Dedicated internal pool, paired benchmarks, security review, drain and rollback drills. | Demonstrate a net improvement over Stage A at realistic load with acceptable tail latency, disk usage and CAS pressure. |

### Required tests

- **State-machine tests.** Use a fake clock and deterministic barriers. Race claim against revoke, expiry, failure, drain and duplicate offers. Inject obsolete generation completions. Assert at most one foreground lease, one speculative job and one writer group per bank. Run Go's race detector.
- **Runner and upload safety.** Test an old runner, wrong epoch, duplicate request, surviving descendant, failed signal, transferred descriptor, timeout and lost response. Verify that uncertain completion causes zero workspace uploads and blocks reuse. Verify that an ordinary nonzero exit with confirmed shutdown still returns logs. Hold an output reader open past local directory close and delay or fail the flush. Deletion must wait for all readers.
- **Security and filesystem correctness.** Run simultaneous access checks under the two real UIDs against workspace paths, aliases, cache files, symlinks, sockets and inherited handles. Attempt sequential state carryover via home, tmp, module caches and surviving children. Compare output digests, executable bits, logs, mmap, rename and case behavior across A and B.
- **Resilience.** Kill the worker or runner at each transition. Fill the disk, stall a cleaner and remove a configured mount. Verify quarantine, bounded retries, no accidental deletion outside the bank and no stale generation promotion.
- **Scheduling.** Test an empty queue, dependency chains, high-priority arrivals, identical roots with different commands, canceled hints, slow CAS, late worker sync and old clients. Verify that speculative work never appears as a second executing action.

### Performance experiment

Run the same target graph under five variants. Keep toolchains, CAS locality, concurrency, permissions and action-result cache policy comparable. Use the same input materializer for the last three variants.

| Variant | Question |
|---|---|
| Current NFSv4.1 | What is the deployed time and throughput baseline? |
| Stock native hardlinks in a controlled benchmark | What is the native reference including input preparation? |
| One private bank with synchronous cleanup | What does independent cloning and isolation cost? |
| Two banks with cleanup only | How much cleanup moves off the critical path? |
| Two banks with cleanup and lookahead | Does preparing the next root pay for speculation and contention? |

Include short compilation, large links, packaging, large roots with sparse reads, cold and warm caches, independent actions and serial dependencies. Randomize paired runs. Start with 30 pairs per class and collect at least 100 observations per class before interpreting p95. Report confidence intervals, thermal conditions, slot saturation and full build wall time. Compare signed-off output equivalence before comparing speed.

Measure start-to-start interval, foreground completion, queue delay, time blocked on cleaning, exposed input preparation, hint lead time, handoff and validation time, upload and flush, and elapsed cleanup. Track staged and in-progress hits separately, wasted bytes, CAS reads, filesystem writes, CPU, peak disk occupancy and quarantines. Include speculative work in total resource cost. Keep digests and lease IDs out of metric labels.

**Rollout rule.** Correctness and isolation failures block rollout. Enable hints only for classes where replay and the canary improve total throughput or build time without violating agreed p95, fairness and resource budgets. If prefetch hurts foreground work, disable it and retain asynchronous cleanup. If cleanup is unsafe, drain the slot, reconcile both banks and route only to a previously approved backend.

## 8. Open decisions for review

1. Which CI pools can share one macOS host under the stated trust model? Which require a VM boundary?
2. Do measured per-bank disk requirements justify separate volumes and duplicated caches, or are directory pairs and host reservations sufficient?
3. How often does a safe candidate become visible early enough to stage inputs before dispatch? Set the hint TTL and request budget from traces.
4. Can both banks produce reproducible paths for all supported Xcode and Swift versions? Decide whether path-sensitive actions belong on a different backend.

Stage A requires coordinated worker and runner changes. Deploy capable runners first, then enable the worker backend on a dedicated pool using the existing scheduler. Drain active leases before downgrading either component. Stage B can be enabled or rolled back independently once Stage A passes its isolation gates.
