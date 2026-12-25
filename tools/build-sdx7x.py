#!/usr/bin/env python3
"""Build, test, and package zte-sdx7x-sip-gateway as an installable OpenWrt v3 APK."""
import argparse
from datetime import datetime, timezone
import hashlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import shutil
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
PKG_NAME = "zte-sdx7x-sip-gateway"
PKG_ARCH = "aarch64_generic"
SDK_APK = "/sdk/openwrt/staging_dir/host/bin/apk"

POST_INSTALL = (ROOT / "openwrt/root/usr/share/e5-sip/package/post-install").read_text(encoding="utf-8")

PRE_REMOVE = (ROOT / "openwrt/root/usr/share/e5-sip/package/pre-deinstall").read_text(encoding="utf-8")


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    return sha256_bytes(path.read_bytes())


def pkg_version() -> str:
    text = (ROOT / "openwrt/Makefile").read_text(encoding="utf-8")
    ver = re.search(r"^PKG_VERSION:=(\S+)$", text, re.M).group(1)
    rel = re.search(r"^PKG_RELEASE:=(\d+)$", text, re.M).group(1)
    return f"{ver}-r{rel}"


def run(cmd, env=None, cwd=ROOT):
    print("+", " ".join(str(c) for c in cmd), flush=True)
    subprocess.run(cmd, cwd=cwd, env=env, check=True)


def check_frontend():
    locked = json.loads((ROOT / "tools/frontend-inputs.json").read_text(encoding="utf-8"))
    for name, entry in locked.items():
        bundle = ROOT / "openwrt/root/www/luci-static/resources/e5-sip/vendor" / entry["bundle"]
        if not bundle.is_file() or sha256_file(bundle) != entry["bundle_sha256"]:
            raise SystemExit(f"Missing or changed pinned browser dependency: {name}")


def find_aarch64_cc():
    zig = Path.home() / "zig/zig"
    if zig.is_file():
        return [str(zig), "cc", "-target", "aarch64-linux-musl", "-dynamic"]
    for cand in ("aarch64-linux-musl-gcc",):
        found = shutil.which(cand)
        if found:
            return [found]
    return None


def file_mode(name: str) -> int:
    if name in ("usr/sbin/e5-sip-gateway", "usr/libexec/sdx7x-audio-bridge", "usr/libexec/sdx7x-qrtr-relay") or name.startswith(
        ("etc/init.d/", "etc/uci-defaults/", "usr/libexec/rpcd/", "www/cgi-bin/")
    ):
        return 0o755
    return 0o644


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--test-only", action="store_true", help="Run offline Go and frontend/i18n tests only")
    ap.add_argument("--sdk-volume", default="e5-openwrt-src", help="Existing OpenWrt SDK Docker volume containing host apk")
    ap.add_argument("--builder-image", default="ubuntu:26.04", help="Existing native Docker image to run host apk")
    args = ap.parse_args()

    source_inputs = runpy.run_path(str(ROOT / "tools/build.py"))["source_inputs"]
    initial_inputs = source_inputs()
    check_frontend()
    catalog_mod = runpy.run_path(str(ROOT / "tools/catalog.py"))
    translations = catalog_mod["load_catalogs"]()

    go_env = dict(os.environ, CGO_ENABLED="0")
    run(
        [
            "go",
            "test",
            "-mod=vendor",
            "./internal/platform",
            "./internal/sdx7x",
            "./internal/media",
            "./internal/sip",
            "./internal/config",
            "./internal/delivery",
            "./internal/gateway",
            "./cmd/e5-sip-gateway",
        ],
        env=go_env,
    )

    if shutil.which("docker"):
        run(["docker", "run", "--rm", "--network", "none", "--platform", "linux/arm64",
             "--entrypoint", "/usr/bin/ucode", "-v", str(ROOT)+":/source:ro",
             "mu300-openwrt-base:25.12.5", "/source/tests/servreg-protocol.uc"])
        run(["docker", "run", "--rm", "--network", "none", "--platform", "linux/arm64",
             "--entrypoint", "/usr/bin/ucode", "-v", str(ROOT)+":/source:ro",
             "mu300-openwrt-base:25.12.5", "/source/tests/voice-nv-controller-test.uc"])
    else:
        shutil.rmtree("/tmp/voice-nv-controller-fixture", ignore_errors=True)
        run(["ucode", str(ROOT / "tests/servreg-protocol.uc")])
        run(["ucode", str(ROOT / "tests/voice-nv-controller-test.uc")])
    run(["node",str(ROOT / "tests/panel.cjs")])

    with tempfile.TemporaryDirectory(prefix="sdx7x-native-test-") as native_tmp:
        test_binary = Path(native_tmp) / "bridge-buffers"
        run(["cc", "-O2", "-Wall", "-Wextra", "-o", str(test_binary),
             str(ROOT / "tests/sdx7x_bridge_buffers.c"), "-ldl", "-lpthread"])
        run([str(test_binary)])

    if args.test_only:
        print("OK: offline tests passed.")
        return

    task = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S") + "-sdx7x"
    out_dir = ROOT / "release" / task
    out_dir.mkdir(parents=True, exist_ok=True)

    files = {
        p.relative_to(ROOT / "openwrt/root").as_posix(): p.read_bytes()
        for p in (ROOT / "openwrt/root").rglob("*")
        if p.is_file() and "__pycache__" not in p.parts and p.suffix not in (".pyc", ".pyo")
    }
    files = runpy.run_path(str(ROOT / "tools/frontend_assets.py"))["prepare"](files)

    with tempfile.TemporaryDirectory(prefix="sdx7x-build-") as tmp_str:
        tmp = Path(tmp_str)
        # Compile Go gateway binary for Linux ARM64.
        gw_bin = tmp / "e5-sip-gateway"
        arm_env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="arm64")
        run(["go", "build", "-mod=vendor", "-trimpath", "-ldflags=-s -w", "-o", str(gw_bin), "./cmd/e5-sip-gateway"], env=arm_env)
        files["usr/sbin/e5-sip-gateway"] = gw_bin.read_bytes()

        # Cross-compile native AudioReach/TinyALSA C bridge (dynamically linked for musl dlopen).
        cc = find_aarch64_cc()
        if not cc:
            raise SystemExit("Missing aarch64 C compiler (zig cc or aarch64-linux-musl-gcc) for sdx7x-audio-bridge")
        bridge_bin = tmp / "sdx7x-audio-bridge"
        if "zig" in Path(cc[0]).name:
            # Zig defaults musl executables to static linking; passing an unused
            # shared library with --as-needed switches the output to dynamic musl
            # (DT_NEEDED: libc.so only) so dlopen("libtinyalsa.so") works at runtime.
            dummy_c = tmp / "dummy.c"
            dummy_so = tmp / "libdummy.so"
            dummy_c.write_text("void _dummy(void) {}\n", encoding="utf-8")
            run([cc[0], "cc", "-target", "aarch64-linux-musl", "-shared", "-o", str(dummy_so), str(dummy_c)])
            run([cc[0], "cc", "-target", "aarch64-linux-musl", "-O2", "-Wall", "-Wextra", "-Wl,--as-needed", "-o", str(bridge_bin), str(ROOT / "native/sdx7x-audio/sdx7x_audio_bridge.c"), str(dummy_so), "-ldl", "-lpthread"])
        else:
            run(cc + ["-O2", "-Wall", "-Wextra", "-o", str(bridge_bin), str(ROOT / "native/sdx7x-audio/sdx7x_audio_bridge.c"), "-ldl", "-lpthread"])
        files["usr/libexec/sdx7x-audio-bridge"] = bridge_bin.read_bytes()
        relay_bin = tmp / "sdx7x-qrtr-relay"
        run(cc + ["-O2", "-Wall", "-Wextra", "-Werror", "-o", str(relay_bin), str(ROOT / "native/sdx7x-servreg/qrtr_relay.c")])
        files["usr/libexec/sdx7x-qrtr-relay"] = relay_bin.read_bytes()


        # Compile LuCI LMO catalogs (zh-cn, tr).
        for language, entries in translations.items():
            target = tmp / ("e5-sip." + catalog_mod["LANGUAGES"][language] + ".lmo")
            catalog_mod["write_catalog"](target, language, entries)
            if target.exists():
                files["usr/lib/lua/luci/i18n/" + target.name] = target.read_bytes()

    files["usr/share/e5-sip/LICENSE"] = (ROOT / "LICENSE").read_bytes()
    files["usr/share/e5-sip/licenses/THIRD-PARTY-NOTICES"] = runpy.run_path(str(ROOT / "tools/vendor-notices.py"))["render"]()
    files["usr/share/e5-sip/licenses/go-qrcode-LICENSE"] = (ROOT / "vendor/github.com/skip2/go-qrcode/LICENSE").read_bytes()
    files["lib/apk/packages/" + PKG_NAME + ".conffiles"] = b"/etc/e5-sip/\n"
    files["lib/apk/packages/" + PKG_NAME + ".list"] = ("".join("/" + p + "\n" for p in sorted(files))).encode()

    # Build OpenWrt v3 APK via existing official host apk tool in Docker.
    ver = pkg_version()
    apk_out = out_dir / f"{PKG_NAME}-{ver}.apk"
    stage_tar = out_dir / ".apk-input.tar"
    scripts = {"post-install": POST_INSTALL, "post-upgrade": POST_INSTALL, "pre-deinstall": PRE_REMOVE}
    with tarfile.open(stage_tar, "w") as tar:
        for name, data in sorted(files.items()):
            item = tarfile.TarInfo("root/" + name)
            item.size = len(data)
            item.mtime = 315619200
            item.mode = file_mode(name)
            tar.addfile(item, io.BytesIO(data))
        for name, body in scripts.items():
            data = body.encode()
            item = tarfile.TarInfo("scripts/" + name)
            item.size = len(data)
            item.mtime = 315619200
            item.mode = 0o755
            tar.addfile(item, io.BytesIO(data))

    apk_infos = [
        "name:" + PKG_NAME,
        "version:" + ver,
        "arch:" + PKG_ARCH,
        "license:GPL-3.0-only",
        "description:Cellular SIP gateway for Qualcomm SDX7x (TopFlow/MU5252 和 U60Pro/MU5250) with QMI Voice, AudioReach bridge, LuCI, WebRTC and voicemail",
        "url:https://github.com/kanoqwq/zte_sdx7x-sip-gateway",
        "origin:" + PKG_NAME,
        "depends:luci-base rpcd jsonfilter ucode ucode-mod-fs ucode-mod-io ucode-mod-uloop ucode-mod-ubus",
    ]
    if shutil.which("docker"):
        shell = 'set -eu; mkdir /tmp/sip-apk; tar -xf /package/.apk-input.tar -C /tmp/sip-apk; exec "$@"'
        mkpkg_cmd = [
            "docker", "run", "--rm", "--network", "none",
            "-v", args.sdk_volume + ":/sdk:ro",
            "-v", str(out_dir) + ":/package",
            args.builder_image,
            "sh", "-c", shell, "sh",
            SDK_APK, "mkpkg",
        ]
        for info in apk_infos:
            mkpkg_cmd += ["--info", info]
        mkpkg_cmd += ["--files", "/tmp/sip-apk/root", "--output", "/package/" + apk_out.name]
        for name in scripts:
            mkpkg_cmd += ["--script", f"{name}:/tmp/sip-apk/scripts/{name}"]
        run(mkpkg_cmd)
        run([
            "docker", "run", "--rm", "--network", "none",
            "-v", args.sdk_volume + ":/sdk:ro",
            "-v", str(out_dir) + ":/package:ro",
            args.builder_image,
            SDK_APK, "verify", "--allow-untrusted", "/package/" + apk_out.name,
        ])
    else:
        with tempfile.TemporaryDirectory(prefix="sdx7x-apk-") as stage_str:
            stage = Path(stage_str)
            with tarfile.open(stage_tar) as tar:
                tar.extractall(stage)
            mkpkg_cmd = ["apk", "mkpkg", "--compat", "3.0.0"]
            for info in apk_infos:
                mkpkg_cmd += ["--info", info]
            mkpkg_cmd += ["--files", str(stage / "root"), "--output", str(apk_out)]
            for name in scripts:
                mkpkg_cmd += ["--script", f"{name}:{stage / 'scripts' / name}"]
            run(mkpkg_cmd)
        run(["apk", "manifest", "--allow-untrusted", str(apk_out)])
    stage_tar.unlink()

    if source_inputs() != initial_inputs:
        raise SystemExit("Source changed during build; candidate is not verified")

    manifest = {
        "task": task,
        "name": PKG_NAME,
        "version": ver,
        "arch": PKG_ARCH,
        "apk": apk_out.name,
        "sha256": sha256_file(apk_out),
        "source_fingerprint": sha256_bytes(json.dumps(initial_inputs, sort_keys=True).encode()),
        "payload_sha256": {name: sha256_bytes(data) for name, data in sorted(files.items())},
    }
    (out_dir / "APK-BUILD.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(manifest, indent=2))


if __name__ == "__main__":
    main()
