# Disposable installed-service acceptance check.
#
# Run on a Linux Nix runner with native KVM (nested KVM inside a VM is not
# assumed). The check boots the real package and service module from
# installed-node.nix and runs the same assertions as
# `installed-acceptance.py --local --quick|--full` against it. No live GitHub
# host, credential, public route or fixture-only launcher participates.
#
# flake.nix exposes this file as a check, for example
#   checks.<system>.installed-staging-quick = import ./test/nixos/installed-staging-vm.nix {
#     inherit pkgs yesiPackage builderPackage runtimePackage; mode = "quick"; };
#   checks.<system>.installed-staging-full  = ... mode = "full";
# and the single command for a native KVM Linux runner is
#   nix build .#checks.<system>.installed-staging-full -L
# The runner lane imports installed-node.nix for the same service definition and
# runs `python3 installed-acceptance.py --local --quick|--full` inside it.
{ pkgs, yesiPackage, builderPackage, runtimePackage, mode ? "full" }:
assert mode == "quick" || mode == "full";
let
  node = import ./installed-node.nix { inherit pkgs yesiPackage builderPackage runtimePackage; };
in pkgs.testers.runNixOSTest {
  name = "yesi-installed-${mode}";
  globalTimeout = 6 * 60 * 60;
  qemu.forceAccel = true;
  nodes.machine = {
    imports = [ node ];
    # The controller, the pinned builder guest and the runtime guest are
    # separate KVM processes; the node itself must be a native KVM host.
    virtualisation = {
      cores = 6;
      memorySize = 12288;
      diskSize = 40960;
      graphics = false;
    };
  };
  testScript = ''
    import importlib.util
    import json

    spec = importlib.util.spec_from_file_location(
        "installed_acceptance", "${./installed-acceptance.py}")
    acceptance = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(acceptance)

    def run(command, timeout):
        status, output = machine.execute(command, timeout=timeout)
        return status, output

    machine.start()
    machine.wait_for_unit("multi-user.target")
    machine.wait_for_unit("yesi-fixture-setup.service")
    machine.wait_for_unit("yesi-fixture-github.service")
    machine.wait_for_open_port(443)
    machine.wait_until_succeeds("test -r /run/yesi-fixture/acceptance-config.json")
    cfg = json.loads(machine.succeed("cat /run/yesi-fixture/acceptance-config.json"))
    acceptance.accept(run, cfg, "${mode}")
  '';
}
