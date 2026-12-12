"""Generate a local-only, disposable Buildbarn installation for trusted benchmarks."""

import json
import sys
from pathlib import Path

root = Path(sys.argv[1]).resolve()
mode = sys.argv[2]
assert mode in ("stock", "arena", "single", "native")
isolated = "--isolated" in sys.argv[3:]
if mode in ("single", "native") and not isolated:
    raise SystemExit("Use --isolated for single/native runs")
allow = {"allow": {}}
mb = 1024 * 1024
common = {"global": {}, "maximumMessageSizeBytes": 4 * mb}


def save(name, config):
    (root / (name + ".json")).write_text(json.dumps(config, indent=2))


def servers(port):
    return [{"listenAddresses": [f"127.0.0.1:{port}"], "authenticationPolicy": allow}]


def local(name, size, **kwargs):
    def file(suffix, n):
        return {"file": {"path": str(root / (name + suffix)), "sizeBytes": n * mb}}

    return {
        "local": dict(
            keyLocationMap={
                "onBlockDevice": file(".keys", 4),
                "maximumGetAttempts": 16,
                "maximumPutAttempts": 64,
            },
            oldBlocks=4,
            currentBlocks=8,
            newBlocks=1,
            blocksOnBlockDevice={"source": file(".blocks", size), "spareBlocks": 2},
            **kwargs,
        )
    }


def endpoint(port):
    return {"address": f"127.0.0.1:{port}"}


save(
    "storage",
    dict(
        common,
        grpcServers=servers(18980),
        schedulers={"": {"endpoint": endpoint(18982)}},
        executeAuthorizer=allow,
        contentAddressableStorageServer={
            "contentAddressableStorage": {
                "chunkStorage": local(
                    "cs",
                    1024,
                    chunkingParameters={"minChunkSizeBytes": 262144, "horizonSizeBytes": 2097152},
                ),
                "chunkMappingStorage": local("cms", 64),
            },
            "getAuthorizer": allow,
            "putAuthorizer": allow,
            "findMissingAuthorizer": allow,
            "maximumChunkCount": 100000,
        },
        actionCache={"backend": local("ac", 64), "getAuthorizer": allow, "putAuthorizer": allow},
    ),
)
rpc = {"grpc": {"client": endpoint(18980)}}
cas = {
    "chunkStorage": rpc,
    "chunkMappingStorage": rpc,
    "cdcParameterCache": {
        "cacheSize": 1000,
        "cacheDuration": "60s",
        "cacheReplacementPolicy": "LEAST_RECENTLY_USED",
    },
}
save(
    "scheduler",
    dict(
        common,
        clientGrpcServers=servers(18982),
        workerGrpcServers=servers(18983),
        contentAddressableStorage=cas,
        executeAuthorizer=allow,
        modifyDrainsAuthorizer=allow,
        killOperationsAuthorizer=allow,
        synchronizeAuthorizer=allow,
        actionRouter={
            "simple": {
                "platformKeyExtractor": {"action": {}},
                "invocationKeyExtractors": [{"toolInvocationId": {}}],
                "initialSizeClassAnalyzer": {
                    "defaultExecutionTimeout": "300s",
                    "maximumExecutionTimeout": "900s",
                },
            }
        },
        platformQueueWithNoWorkersTimeout="60s",
    ),
)
mount = str(root / "build")
socket = str(root / "runner.sock")
save(
    "runner",
    {
        "buildDirectoryPath": mount,
        "experimentalLinuxBubblewrap": isolated,
        "global": {},
        "grpcServers": [{"listenPaths": [socket], "authenticationPolicy": allow}],
    },
)
worker = dict(
    common,
    blobstore={"actionCache": rpc, "contentAddressableStorage": cas},
    portalUrl="http://localhost/",
    scheduler=endpoint(18983),
    buildDirectories=[
        {
            "virtual": {
                "maximumExecutionTimeoutCompensation": "60s",
                "maximumWritableFileUploadDelay": "10s",
                "mount": {
                    "mountPath": mount,
                    "fuse": {
                        "directoryEntryValidity": "300s",
                        "inodeAttributeValidity": "300s",
                        "mountMethod": "DIRECT",
                    },
                },
            },
            "runners": [
                {
                    "endpoint": {"address": "unix://" + socket},
                    "concurrency": 2,
                    "instanceNamePrefix": "bench",
                    "platform": {"properties": [{"name": "OSFamily", "value": "linux"}]},
                    "maximumFilePoolFileCount": 100000,
                    "maximumFilePoolSizeBytes": 256 * mb,
                    "workerId": {"hostname": "localhost"},
                }
            ],
        }
    ],
    inputDownloadConcurrency=10,
    outputUploadConcurrency=10,
    directoryCache={
        "maximumCount": 1000,
        "maximumSizeBytes": mb,
        "cacheReplacementPolicy": "LEAST_RECENTLY_USED",
    },
)
if mode == "native":
    directory = worker["buildDirectories"][0]
    del directory["virtual"]
    (root / "inputs").mkdir(exist_ok=True)
    directory["native"] = {
        "buildDirectoryPath": mount,
        "cacheDirectoryPath": str(root / "inputs"),
        "maximumCacheFileCount": 100000,
        "maximumCacheSizeBytes": 512 * mb,
        "experimentalPrivateWorkspaces": True,
    }
elif mode == "stock":
    worker["filePool"] = {
        "blockDevice": {"file": {"path": str(root / "bitmap"), "sizeBytes": 1024 * mb}}
    }
else:
    worker["buildDirectories"][0]["runners"][0]["experimentalSectorArenaDirectory"] = str(root)
    if mode == "single":
        worker["buildDirectories"][0]["runners"][0]["experimentalSectorBankCount"] = 1
save("worker", worker)
