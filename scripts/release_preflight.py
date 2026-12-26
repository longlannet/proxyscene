#!/usr/bin/env python3
"""Require a new stable version above a single, verified public Latest."""

import argparse
import http.client
import importlib.util
import os
from pathlib import Path
import re
import sys
from urllib.parse import urlsplit


# The workflow runs with -I. Load only the verifier from this checkout.
_spec = importlib.util.spec_from_file_location(
    "proxyscene_mirror_release", Path(__file__).resolve().with_name("mirror_release.py"))
mirror = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(mirror)


def _get(url, *, require_absent=False):
    """Make one HTTPS GET. Never follow a redirect or retry an error."""
    target = urlsplit(url)
    headers = {"User-Agent": "proxyscene-release-preflight", "Cache-Control": "no-cache"}
    if url.startswith(mirror.API_BASE + "/"):
        headers.update({"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"})
        token = os.environ.get("GH_TOKEN")
        if token:
            if len(token) > mirror.MAX_API_TOKEN_BYTES or not re.fullmatch(r"[A-Za-z0-9._~+/-]+=*", token):
                raise mirror.MirrorError("invalid GH_TOKEN syntax")
            headers["Authorization"] = "Bearer " + token
    elif url != mirror.MIRROR_BASE + "/latest.json" or require_absent:
        raise mirror.MirrorError("unexpected release metadata URL")
    connection = http.client.HTTPSConnection(target.hostname, timeout=mirror.API_TIMEOUT)
    try:
        connection.request("GET", target.path, headers=headers)
        with connection.getresponse() as response:
            if require_absent:
                if response.status != 404:
                    raise mirror.MirrorError(
                        f"expected HTTP 404 for unused tag or release, got {response.status}: {url}")
                return
            if response.status != 200:
                raise mirror.MirrorError(f"expected HTTP 200, got {response.status}: {url}")
            length = response.length
            data = response.read(mirror.MAX_METADATA_BYTES + 1)
            if len(data) > mirror.MAX_METADATA_BYTES or (length is not None and len(data) != length):
                raise mirror.MirrorError(f"oversized or incomplete metadata: {url}")
            return mirror._decode_json(data)
    except (OSError, http.client.HTTPException, RecursionError) as exc:
        raise mirror.MirrorError(f"cannot read release metadata: {url}") from exc
    finally:
        connection.close()


def check_version(version):
    candidate = mirror.version_key(version)
    latest = _get(mirror.API_BASE + "/releases/latest")
    tag = mirror.validate_tag(latest.get("tag_name"))
    if (latest.get("immutable") is not True or latest.get("draft") is not False
            or latest.get("prerelease") is not False):
        raise mirror.MirrorError("GitHub Latest must be a published immutable stable release")
    release_id = mirror._positive_integer(latest.get("id"), "release ID", 2**63 - 1)
    published_at = mirror._timestamp(latest.get("published_at"))

    # target_commitish can be a branch. Bind the mirror to the actual tag ref.
    reference = _get(mirror.API_BASE + "/git/ref/tags/" + tag)
    obj = reference.get("object")
    if (reference.get("ref") != "refs/tags/" + tag or not isinstance(obj, dict)
            or obj.get("type") != "commit" or not isinstance(obj.get("sha"), str)
            or not mirror.COMMIT_PATTERN.fullmatch(obj["sha"])):
        raise mirror.MirrorError("GitHub Latest tag must point directly to a commit")

    expected = {"version": tag[1:], "tag": tag, "base_url": mirror.MIRROR_BASE + "/" + tag,
                "commit": obj["sha"], "release_id": release_id, "published_at": published_at}
    manifest = _get(mirror.MIRROR_BASE + "/latest.json")
    # JSON true and 1.0 compare equal to integer 1 in Python.
    if type(manifest.get("release_id")) is not int or manifest != expected:
        raise mirror.MirrorError(f"mirror latest.json disagrees with GitHub Latest {tag}")
    if candidate <= mirror.version_key(tag):
        raise mirror.MirrorError(f"candidate {version} must be newer than GitHub and mirror Latest {tag}")

    # Local anonymous reads only see public objects. Check again at publication.
    _get(mirror.API_BASE + "/git/ref/tags/" + version, require_absent=True)
    _get(mirror.API_BASE + "/releases/tags/" + version, require_absent=True)
    return tag


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--version", required=True)
    args = parser.parse_args()
    try:
        previous = check_version(args.version)
    except mirror.MirrorError as exc:
        print(f"Release preflight failed: {exc}", file=sys.stderr)
        return 1
    print(f"Release preflight passed: GitHub and mirror Latest {previous} -> {args.version}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
