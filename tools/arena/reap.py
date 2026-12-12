"""Reap detached bubblewrap children when the host's PID 1 does not."""

import ctypes
import os
import signal
import subprocess
import sys

PR_SET_CHILD_SUBREAPER = 36
libc = ctypes.CDLL(None, use_errno=True)
if libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0:
    raise OSError(ctypes.get_errno(), "prctl(PR_SET_CHILD_SUBREAPER)")
runner = subprocess.Popen(sys.argv[1:])
signal.signal(signal.SIGTERM, lambda *_: runner.terminate())
while True:
    pid, status = os.wait()
    if pid == runner.pid:
        runner.returncode = os.waitstatus_to_exitcode(status)
        sys.exit(runner.returncode)
