"""Execute the actual workflow shell blocks with isolated command fixtures."""

import json
from pathlib import Path
import re
import subprocess
import tempfile
import unittest


WORKFLOW = Path(__file__).resolve().parents[1] / ".github/workflows/mirror-publish.yml"
RELEASE_WORKFLOW = WORKFLOW.with_name("release.yml")
DISPATCH_WORKFLOW = WORKFLOW.with_name("mirror-release.yml")
SSH_STEP = "Check SSH access or synchronize and verify the release"


def mapping_block(name, lines, indent):
    """Read a block mapping from the repository's actionlint-validated YAML."""
    start = lines.index(" " * indent + name + ":")
    body = []
    for line in lines[start + 1:]:
        if line and not line.startswith(" " * (indent + 2)):
            break
        body.append(line)
    return body


def direct_entries(lines, indent):
    entries = {}
    for line in lines:
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if len(line) - len(line.lstrip()) == indent:
            name, separator, value = line.strip().partition(":")
            if not separator or name in entries:
                raise AssertionError("invalid or duplicate mapping entry: " + line)
            entries[name] = value.strip()
    return entries


def block(name, workflow=WORKFLOW):
    lines = workflow.read_text().splitlines()
    start = lines.index("      - name: " + name)
    for start in range(start + 1, len(lines)):
        if lines[start] == "        run: |":
            break
    else:
        raise AssertionError("missing run block: " + name)
    body = []
    for line in lines[start + 1:]:
        if line and not line.startswith("          "):
            break
        body.append(line[10:] if line else "")
    return "\n".join(body) + "\n"


class WorkflowTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="proxyscene-workflow-test-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.calls = self.root / "calls"
        self.environment = {"PATH": "/usr/bin:/bin", "RUNNER_TEMP": str(self.root),
                            "PREFLIGHT": "false", "GH_TOKEN": "fixture-token",
                            "TAG": "v0.9.0", "MIRROR_HOST": "mirror.example",
                            "MIRROR_PORT": "22", "MIRROR_USER": "psmirror",
                            "MIRROR_SSH_KEY": "fixture-private-key", "MIRROR_KNOWN_HOSTS": "fixture-host-pin",
                            "GITHUB_STEP_SUMMARY": str(self.root / "summary"),
                            "GITHUB_REPOSITORY": "longlannet/proxyscene", "GITHUB_EVENT_NAME": "workflow_dispatch",
                            "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": "a" * 40,
                            "TRUSTED_WORKFLOW_SHA": "a" * 40, "MIRROR_CONFIGURED": "true",
                            "CALLS": str(self.calls), "LATEST_TAG": "v0.9.0", "FAIL_STAGE": ""}

    def stub(self, name, body):
        path = self.bin / name
        path.write_text("#!/bin/bash\nset -eu\n" + body)
        path.chmod(0o755)

    def execute(self, name, workflow=WORKFLOW):
        return subprocess.run(["bash", "-c", block(name, workflow)], env=self.environment,
                              text=True, capture_output=True, timeout=20)

    def install_stubs(self):
        self.environment["PATH"] = str(self.bin) + ":/usr/bin:/bin"
        self.stub("ssh-keygen", r'''
[[ -z "${MIRROR_SSH_KEY+x}${MIRROR_KNOWN_HOSTS+x}${GH_TOKEN+x}" ]]
case "$1" in
    -y) [[ "$FAIL_STAGE" != key ]] ;;
    -F)
        expected="$MIRROR_HOST"
        [[ "$MIRROR_PORT" == 22 ]] || expected="[$MIRROR_HOST]:$MIRROR_PORT"
        [[ "$2" == "$expected" && "$FAIL_STAGE" != pin ]] ;;
    *) exit 1 ;;
esac
''')
        self.stub("gh", r'''
[[ "$PREFLIGHT" == false && "$GH_TOKEN" == fixture-token ]]
printf '%s\n' "$LATEST_TAG"
''')
        self.stub("ssh", r'''
command="${!#}"
[[ -z "${MIRROR_SSH_KEY+x}${MIRROR_KNOWN_HOSTS+x}${GH_TOKEN+x}" ]]
dirs=("$RUNNER_TEMP"/proxyscene-mirror-ssh.*)
dir=${dirs[0]}
[[ "$(stat -c '%a' "$dir")" == 700 ]]
[[ "$(stat -c '%a' "$dir/key")" == 600 && "$(stat -c '%a' "$dir/known_hosts")" == 600 ]]
for option in '-F /dev/null' "-i $dir/key" "-p $MIRROR_PORT" '-o IdentitiesOnly=yes' '-o IdentityAgent=none' \
              '-o BatchMode=yes' '-o StrictHostKeyChecking=yes' '-o PreferredAuthentications=publickey' \
              '-o ForwardAgent=no' '-o ClearAllForwardings=yes' "-o UserKnownHostsFile=$dir/known_hosts" \
              '-o GlobalKnownHostsFile=/dev/null' '-o UpdateHostKeys=no'; do
    [[ " $* " == *" $option "* ]] || { echo "missing $option" >&2; exit 1; }
done
if [[ "$PREFLIGHT" == true ]]; then
    [[ "$command" == "$MIRROR_USER@$MIRROR_HOST" && " $* " == *" -S $dir/control "* ]]
    [[ "$*" != *"$TAG"* && "$*" != *'proxyscene-mirror '* ]]
    case " $* " in
        *' -o ControlPersist=30 -M -N -f '*)
            echo connect >> "$CALLS"
            [[ "$FAIL_STAGE" != connect ]]
            /usr/bin/python3 -I -B -c 'import socket,sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$dir/control" ;;
        *' -O check '*)
            echo check >> "$CALLS"
            [[ -S "$dir/control" && "$FAIL_STAGE" != check ]] ;;
        *' -O exit '*)
            echo close >> "$CALLS"
            [[ -S "$dir/control" ]]
            rm -- "$dir/control"
            [[ "$FAIL_STAGE" != close ]] ;;
        *) exit 1 ;;
    esac
    exit 0
fi
printf '%s\n' "$command" >> "$CALLS"
if [[ "$command" == *' sync '* && "$FAIL_STAGE" == sync ]]; then exit 41; fi
if [[ "$command" == *' promote '* && "$FAIL_STAGE" == promote ]]; then exit 42; fi
''')
        self.stub("python3", r'''
[[ "$PREFLIGHT" == false && "$GH_TOKEN" == fixture-token ]]
case " $* " in
    *' --stable '*) stage=stable ;;
    *) stage=public ;;
esac
printf 'verify %s\n' "$stage" >> "$CALLS"
[[ "$FAIL_STAGE" != "$stage" ]]
''')

    def test_only_trusted_entry_configuration_is_accepted(self):
        result = self.execute("Validate trusted source and deployment configuration")
        self.assertEqual(result.returncode, 0, result.stderr)
        cases = {"GITHUB_REF": "refs/tags/v0.9.0", "GITHUB_EVENT_NAME": "pull_request",
                 "GITHUB_REPOSITORY": "attacker/proxyscene", "GITHUB_SHA": "b" * 40,
                 "MIRROR_CONFIGURED": "false", "TAG": "v0.9.0;touch injected",
                 "MIRROR_HOST": "-oProxyCommand=bad", "MIRROR_PORT": "022", "MIRROR_USER": "root@other"}
        for key, value in cases.items():
            with self.subTest(variable=key):
                original = self.environment[key]
                self.environment[key] = value
                result = self.execute("Validate trusted source and deployment configuration")
                self.environment[key] = original
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((self.root / "injected").exists())

    def test_release_requires_configured_mirror(self):
        step = "Require configured mirror before release"
        result = self.execute(step, RELEASE_WORKFLOW)
        self.assertEqual(result.returncode, 0, result.stderr)
        for value in (None, "", "false", "TRUE", "true ", "1"):
            with self.subTest(configured=value):
                if value is None:
                    self.environment.pop("MIRROR_CONFIGURED", None)
                else:
                    self.environment["MIRROR_CONFIGURED"] = value
                result = self.execute(step, RELEASE_WORKFLOW)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("PROXYSCENE_RELEASE_MIRROR_CONFIGURED=true", result.stderr)

    def test_systemd_baselines_match_installer_pins_and_public_summary(self):
        canary = block("Disposable systemd and mirror install and baseline upgrade canaries", RELEASE_WORKFLOW)
        versions = re.search(r"^versions=\(([^)]+)\)", canary, re.M)[1].split()
        digests = re.search(r"^digests=\(([^)]+)\)", canary, re.M)[1].split()
        self.assertEqual(len(versions), len(digests))
        self.assertEqual(len(set(versions)), len(versions))
        pins = dict(zip(versions, digests))
        self.assertEqual(pins["v0.13.0"], "424edc642dd3c6688a4320359ff002a33d1cfabd70ad1b86a80e5a01cbdcaae2")
        self.assertEqual(pins["v0.14.0"], "67f3ddcec8786ff5adea0817cf80a982b5822ce878959a1133ac1c14fb0c8007")
        self.assertEqual(pins["v0.15.0"], "5bfc3c9b5b2a8c35f2633f9f7b9da89cd213329d23d556206d1f4f1a692e2e8a")
        # Run only the digest lookup, outside both container entry points.
        script = Path(__file__).with_name("systemd-integration-test.sh").read_text()
        lookup = script[:script.index("require_command() {")] + 'upgrade_baseline_identity "$1"\n'
        for tag, digest in pins.items():
            self.assertRegex(digest, r"^[a-f0-9]{64}$")
            result = subprocess.run(["bash", "-c", lookup, "lookup", digest], env=self.environment,
                                    text=True, capture_output=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.split()[0], tag)
            if tag in ("v0.13.0", "v0.14.0", "v0.15.0"):
                self.assertEqual(result.stdout.split()[1], "1.27.5")

        evidence = self.root / "proxyscene-systemd-canary-evidence"
        evidence.mkdir()
        for code in (None, 1, 0):
            if code is not None:
                (evidence / "v0.13.0.json").write_text(json.dumps({"exit_code": code, "log": "fixture-private"}))
            result = self.execute("Prepare minimal release canary summary", RELEASE_WORKFLOW)
            self.assertEqual(result.returncode, 0, result.stderr)
            summary = (self.root / "proxyscene-release-canary-summary.json").read_text()
            self.assertNotIn("fixture-private", summary)
            checks = [item for item in json.loads(summary)["checks"] if item["name"].startswith("systemd-baseline-")]
            self.assertEqual([item["name"] for item in checks], ["systemd-baseline-" + tag for tag in versions])
            check = checks[versions.index("v0.13.0")]
            self.assertEqual(check, {"name": "systemd-baseline-v0.13.0", "executed": code is not None,
                                     "passed": code == 0, "exit_code": code})

    def test_release_and_retry_use_the_same_worker_and_only_named_mirror_secrets(self):
        expected_secrets = {
            name: "${{ secrets." + name + " }}"
            for name in ("MIRROR_SSH_KEY", "MIRROR_KNOWN_HOSTS")
        }
        for workflow, job in ((RELEASE_WORKFLOW, "mirror-preflight"), (RELEASE_WORKFLOW, "mirror"),
                              (DISPATCH_WORKFLOW, "mirror")):
            with self.subTest(workflow=workflow.name, job=job):
                jobs = mapping_block("jobs", workflow.read_text().splitlines(), 0)
                mirror = mapping_block(job, jobs, 2)
                entries = direct_entries(mirror, 4)
                self.assertEqual(entries["uses"], "./.github/workflows/" + WORKFLOW.name)
                self.assertNotIn("if", entries)
                self.assertEqual(direct_entries(mapping_block("secrets", mirror, 4), 6), expected_secrets)
                self.assertEqual(direct_entries(mapping_block("permissions", mirror, 4), 6), {"contents": "read"})
                arguments = direct_entries(mapping_block("with", mirror, 4), 6)
                if job == "mirror-preflight":
                    self.assertEqual(arguments, {"tag": "${{ inputs.version }}", "preflight": "true"})
                    self.assertEqual(entries["needs"], "build")
                    recheck = direct_entries(mapping_block("release-preflight", jobs, 2), 4)
                    publish = direct_entries(mapping_block("publish", jobs, 2), 4)
                    self.assertEqual(recheck["needs"], "mirror-preflight")
                    self.assertEqual(publish["needs"], "[build, release-preflight]")
                    self.assertNotIn("if", recheck)
                    self.assertNotIn("if", publish)
                elif workflow == RELEASE_WORKFLOW:
                    self.assertEqual(arguments, {"tag": "${{ inputs.version }}"})
                    self.assertEqual(entries["needs"], "verify")
                else:
                    self.assertEqual(arguments, {"tag": "${{ inputs.tag }}"})

        lines = WORKFLOW.read_text().splitlines()
        workflow_call = mapping_block("workflow_call", mapping_block("on", lines, 0), 2)
        secret_declarations = mapping_block("secrets", workflow_call, 4)
        self.assertEqual(set(direct_entries(secret_declarations, 6)), set(expected_secrets))
        for name in expected_secrets:
            self.assertEqual(direct_entries(mapping_block(name, secret_declarations, 6), 8), {"required": "false"})
        worker = mapping_block("mirror", mapping_block("jobs", lines, 0), 2)
        self.assertEqual(direct_entries(worker, 4)["environment"], "release-mirror")

    def test_preflight_skips_release_downloads_and_separates_deployments(self):
        lines = WORKFLOW.read_text().splitlines()
        workflow_call = mapping_block("workflow_call", mapping_block("on", lines, 0), 2)
        inputs = mapping_block("inputs", workflow_call, 4)
        self.assertEqual(direct_entries(mapping_block("preflight", inputs, 6), 8),
                         {"type": "boolean", "default": "false"})
        concurrency = direct_entries(mapping_block("concurrency", lines, 0), 2)
        self.assertEqual(concurrency["group"], "${{ inputs.preflight && 'proxyscene-release-mirror-preflight' "
                         "|| 'proxyscene-release-mirror-stable' }}")
        for step in ("Checkout trusted workflow revision", "Install verification tools",
                     "Prepare and verify canonical GitHub assets"):
            self.assertEqual(lines[lines.index("      - name: " + step) + 1], "        if: ${{ !inputs.preflight }}")
        self.assertIn("          PREFLIGHT: ${{ toJSON(inputs.preflight) }}", lines)
        self.assertIn("          GH_TOKEN: ${{ !inputs.preflight && github.token || '' }}", lines)
        evidence = lines.index("      - name: Retain mirror verification evidence")
        self.assertEqual(lines[evidence + 1], "        if: ${{ always() && !inputs.preflight }}")

    def test_preflight_authenticates_and_closes_without_a_remote_command(self):
        self.install_stubs()
        self.environment.update(PREFLIGHT="true", GH_TOKEN="", MIRROR_PORT="2222", TAG="v0.13.0")
        result = self.execute(SSH_STEP)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls.read_text().splitlines(), ["connect", "check", "close"])
        self.assertIn("No remote command", (self.root / "summary").read_text())
        self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])

    def test_preflight_fails_closed_and_cleans_up(self):
        self.install_stubs()
        self.environment.update(PREFLIGHT="true", GH_TOKEN="")
        for stage, calls in (("key", []), ("pin", []), ("connect", ["connect"]),
                             ("check", ["connect", "check", "close"]), ("close", ["connect", "check", "close"])):
            with self.subTest(stage=stage):
                self.calls.unlink(missing_ok=True)
                self.environment["FAIL_STAGE"] = stage
                result = self.execute(SSH_STEP)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(self.calls.read_text().splitlines() if self.calls.exists() else [], calls)
                self.assertFalse((self.root / "summary").exists())
                self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])

    def test_invalid_mode_cannot_reach_the_mirror(self):
        self.install_stubs()
        for value in ("", "TRUE", "0", "True", "true "):
            with self.subTest(mode=value):
                self.environment["PREFLIGHT"] = value
                result = self.execute(SSH_STEP)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.calls.exists())

    def test_sync_and_public_verification_precede_promotion_and_cleanup(self):
        self.install_stubs()
        result = self.execute(SSH_STEP)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls.read_text().splitlines(),
                         ["proxyscene-mirror sync v0.9.0", "verify public",
                          "proxyscene-mirror promote v0.9.0", "verify stable"])
        self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])

    def test_failure_at_each_stage_stops_the_remaining_actions(self):
        self.install_stubs()
        full = ["proxyscene-mirror sync v0.9.0", "verify public", "proxyscene-mirror promote v0.9.0", "verify stable"]
        for index, stage in enumerate(("sync", "public", "promote", "stable")):
            with self.subTest(stage=stage):
                self.calls.unlink(missing_ok=True)
                self.environment["FAIL_STAGE"] = stage
                result = self.execute(SSH_STEP)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(self.calls.read_text().splitlines(), full[:index + 1])
                self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])

    def test_old_release_is_archived_without_changing_latest(self):
        self.install_stubs()
        self.environment["LATEST_TAG"] = "v0.10.0"
        result = self.execute(SSH_STEP)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls.read_text().splitlines(), ["proxyscene-mirror sync v0.9.0", "verify public"])
        self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])

    def test_missing_credentials_fail_before_contacting_mirror(self):
        self.install_stubs()
        for name in ("MIRROR_SSH_KEY", "MIRROR_KNOWN_HOSTS"):
            original = self.environment[name]
            for value in (None, ""):
                with self.subTest(credential=name, value=value):
                    if value is None:
                        self.environment.pop(name, None)
                    else:
                        self.environment[name] = value
                    result = self.execute(SSH_STEP)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("Mirror credentials are unavailable", result.stderr)
                    self.assertIn("release-mirror Environment", result.stderr)
                    self.assertIn("named secret mappings", result.stderr)
                    self.assertNotIn("fixture-private-key", result.stderr)
                    self.assertFalse(self.calls.exists())
                    self.assertEqual(list(self.root.glob("proxyscene-mirror-ssh.*")), [])
            self.environment[name] = original


if __name__ == "__main__":
    unittest.main()
