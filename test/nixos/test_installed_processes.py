"""Check the installed acceptance process detector without booting a VM."""
import runpy
import shlex
import tempfile
import unittest
from pathlib import Path


acceptance = runpy.run_path(str(Path(__file__).with_name("installed-acceptance.py")))


class InstalledProcessesTest(unittest.TestCase):
    def test_counts_wrapped_and_plain_qemu_by_executable(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            unit = "yesi-runtime.service"
            cgroup = root / "cgroup" / "system.slice" / unit
            cgroup.mkdir(parents=True)
            # PID 104 has exited since the cgroup was read.
            (cgroup / "cgroup.procs").write_text("101\n102\n103\n104\n")
            for pid, comm, executable in (
                (101, ".qemu-system-aa", ".qemu-system-aarch64-wrapped"),
                (102, "qemu-system-x86", "qemu-system-x86_64"),
                (103, "yesi-guest-runt", "yesi-guest-runtime"),
            ):
                proc = root / "proc" / str(pid)
                proc.mkdir(parents=True)
                (proc / "comm").write_text(comm + "\n")
                (proc / "exe").symlink_to("/nix/store/fixture/bin/" + executable)

            def run(command, timeout):
                for prefix, name in (("/sys/fs/cgroup/", "cgroup"), ("/proc/", "proc")):
                    command = command.replace(prefix, shlex.quote(str(root / name)) + "/")
                return acceptance["local_run"](command, timeout)

            installed = acceptance["Installed"](run, {}, "quick")
            self.assertEqual(installed.qemu_pids(unit), [101, 102])


if __name__ == "__main__":
    unittest.main()
