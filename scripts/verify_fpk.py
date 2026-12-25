# -*- coding: utf-8 -*-
"""
Verify fpk-src structure and built *.fpk packages (generic for any fpk app).
Usage:  python verify_fpk.py [package.fpk ...]
Env:    FPK_SRC=<src dir>           default: fpk-src
        FPK_BIN_PATTERN=vlmcsd-*    default: none (only checks app.tgz opens)
Exit code 0 = all checks passed.
"""
import glob
import json
import os
import sys
import tarfile

ROOT = os.getcwd()
SRC = os.environ.get("FPK_SRC") or os.path.join(ROOT, "fpk-src")
BIN_PATTERN = os.environ.get("FPK_BIN_PATTERN")

CMD_SCRIPTS = [
    "install_init", "install_callback",
    "uninstall_init", "uninstall_callback",
    "upgrade_init", "upgrade_callback",
    "main", "config_init", "config_callback",
]
ALLOWED_TYPES = {"text", "password", "radio", "checkbox", "select", "switch", "tips"}

errors = []
warnings = []


def fail(msg):
    errors.append(msg)


def warn(msg):
    warnings.append(msg)


def check_lf(path, label):
    data = open(path, "rb").read()
    if b"\r" in data:
        fail("%s contains CR (must be LF only)" % label)


def load_wizard(path, label):
    check_lf(path, label)
    try:
        data = json.load(open(path, "rb"))
    except Exception as exc:
        fail("%s invalid JSON: %s" % (label, exc))
        return None
    if not isinstance(data, list) or not data:
        fail("%s must be a non-empty JSON array of steps" % label)
        return None
    for si, step in enumerate(data):
        if "stepTitle" not in step or "items" not in step:
            fail("%s step %d missing stepTitle/items" % (label, si))
            continue
        for item in step["items"]:
            t = item.get("type")
            if t not in ALLOWED_TYPES:
                fail("%s has unsupported control type %r (allowed: %s)"
                     % (label, t, sorted(ALLOWED_TYPES)))
            field = item.get("field")
            # fnOS 实测：field 必须自带 wizard_ 前缀，callback 环境变量与 field 同名。
            # 缺前缀时回调里的 wizard_* 变量全部为空（warning，兼容历史写法）。
            if field and not field.startswith("wizard_"):
                warn("%s field %r should include the wizard_ prefix, e.g. \"wizard_%s\"; "
                     "callback env var equals the field name on current fnOS"
                     % (label, field, field))
            if t == "switch" and "initValue" in item:
                iv = item["initValue"]
                if not isinstance(iv, str) or iv not in ("true", "false"):
                    fail('%s switch %s initValue must be string "true"/"false", got %r'
                         % (label, item.get("field"), iv))
    return data


# ---------- fpk-src checks ----------
if not os.path.isdir(SRC):
    fail("fpk-src not found at %s" % SRC)
else:
    manifest = os.path.join(SRC, "manifest")
    if not os.path.isfile(manifest):
        fail("manifest missing")
    else:
        check_lf(manifest, "manifest")
        keys = {}
        for line in open(manifest, "rb").read().decode().splitlines():
            if "=" in line:
                k, v = line.split("=", 1)
                keys[k.strip()] = v.strip()
        for required in ("appname", "version", "platform"):
            if required not in keys:
                fail("manifest missing key %s" % required)
        if keys.get("platform") not in ("x86", "arm"):
            fail("manifest platform must be x86 or arm, got %r" % keys.get("platform"))

    cmd_dir = os.path.join(SRC, "cmd")
    for name in CMD_SCRIPTS:
        p = os.path.join(cmd_dir, name)
        if not os.path.isfile(p):
            fail("cmd/%s missing" % name)
        else:
            check_lf(p, "cmd/%s" % name)

    for wiz in ("wizard/install", "wizard/config"):
        p = os.path.join(SRC, wiz)
        if os.path.isfile(p):
            load_wizard(p, wiz)
        else:
            warn("%s not present" % wiz)

    for leftover in ("_probe",):
        if os.path.exists(os.path.join(ROOT, leftover)):
            warn("%s/ left behind, remove before delivery" % leftover)

# ---------- built fpk checks ----------
packages = sys.argv[1:] or sorted(glob.glob(os.path.join(ROOT, "*.fpk")))
if not packages:
    warn("no built *.fpk found")

for pkg in packages:
    if not os.path.isfile(pkg):
        fail("package not found: %s" % pkg)
        continue
    label = os.path.basename(pkg)
    try:
        t = tarfile.open(pkg, "r:gz")
    except Exception as exc:
        fail("%s not a readable tar.gz: %s" % (label, exc))
        continue
    names = set(t.getnames())
    for required in ("manifest", "cmd/main", "app.tgz"):
        if required not in names:
            fail("%s missing %s" % (label, required))
    for name in names:
        if name.startswith("cmd/") and not name.endswith("/"):
            if b"\r" in t.extractfile(name).read():
                fail("%s!%s has CR line endings" % (label, name))
    for wiz in ("wizard/install", "wizard/config"):
        if wiz in names:
            try:
                wiz_data = json.load(t.extractfile(wiz))
                for step in wiz_data if isinstance(wiz_data, list) else []:
                    for item in step.get("items", []):
                        f = item.get("field")
                        if f and not f.startswith("wizard_"):
                            warn("%s!%s field %r lacks wizard_ prefix" % (label, wiz, f))
            except Exception as exc:
                fail("%s %s invalid JSON: %s" % (label, wiz, exc))
    if "app.tgz" in names:
        try:
            inner = tarfile.open(fileobj=t.extractfile("app.tgz"))
            inner_names = set(inner.getnames())
            if BIN_PATTERN:
                import fnmatch
                matched = [n for n in inner_names
                           if fnmatch.fnmatch(os.path.basename(n), BIN_PATTERN)]
                if not matched:
                    fail("%s app.tgz missing binaries matching %s"
                         % (label, BIN_PATTERN))
        except Exception as exc:
            fail("%s app.tgz unreadable: %s" % (label, exc))
    t.close()

# ---------- report ----------
for w in warnings:
    print("WARN:", w)
for e in errors:
    print("FAIL:", e)

if errors:
    print("\n%d error(s), %d warning(s)" % (len(errors), len(warnings)))
    sys.exit(1)
print("OK - all checks passed (%d warning(s)); verified %d package(s)"
      % (len(warnings), len(packages)))
