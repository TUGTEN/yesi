# Run inside the disposable NixOS controller VM, not on macOS.
{ pkgs }:
let
  initramfs = pkgs.runCommand "yesi-kvm-probe-initramfs" {
    nativeBuildInputs = [ pkgs.cpio pkgs.gzip ];
  } ''
    mkdir -p root/bin
    cp ${pkgs.pkgsStatic.busybox}/bin/busybox root/bin/busybox
    ln -s busybox root/bin/sh
    cat > root/init <<'EOF'
    #!/bin/sh
    echo YESI_KVM_GUEST_BOOTED
    exec /bin/busybox poweroff -f
    EOF
    chmod +x root/init
    (cd root; find . -print0 | cpio --null -o --format=newc --reproducible) | gzip -n > "$out"
  '';
  system = pkgs.stdenv.hostPlatform.system;
  machine = if system == "aarch64-linux" then "virt,gic-version=3,its=off" else "q35";
  console = if system == "aarch64-linux" then "ttyAMA0" else "ttyS0";
  qemu = if system == "aarch64-linux" then "qemu-system-aarch64" else "qemu-system-x86_64";
in
assert builtins.elem system [ "aarch64-linux" "x86_64-linux" ];
pkgs.writeShellApplication {
  name = "yesi-kvm-probe";
  runtimeInputs = [ pkgs.coreutils pkgs.gnugrep pkgs.qemu_kvm ];
  text = ''
    if [[ $# != 1 ]]; then
      echo 'usage: yesi-kvm-probe /run/current-system/kernel' >&2
      exit 2
    fi
    output=$(mktemp)
    trap 'rm -f "$output"' EXIT
    timeout --kill-after=5s 80s ${qemu} -no-user-config -nodefaults \
      -machine ${machine} -cpu host -accel kvm -m 768 -smp 1 \
      -display none -serial stdio -monitor none -nic none -no-reboot \
      -kernel "$1" -initrd ${initramfs} -append 'console=${console} earlycon ignore_loglevel panic=1 rdinit=/init' \
      2>&1 | tee "$output"
    grep -q '^YESI_KVM_GUEST_BOOTED' "$output"
    printf '%s\n' 'Nested guest booted and powered off with KVM (no emulation fallback).'
  '';
}
