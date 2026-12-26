#!/usr/bin/env python3
"""Offline tests for the two public Latest identities and candidate checks."""

import http.client
import io
import json
import os
import sys
import unittest
from unittest import mock

import release_preflight as preflight


class ReleasePreflightTests(unittest.TestCase):
    def setUp(self):
        environment = mock.patch.dict(os.environ, {"GH_TOKEN": "", "GITHUB_TOKEN": "unused"})
        environment.start()
        self.addCleanup(environment.stop)
        self.latest = {"tag_name": "v1.9.9", "target_commitish": "main", "id": 1,
                       "published_at": "2020-01-02T03:04:05Z", "immutable": True,
                       "draft": False, "prerelease": False}
        self.ref = {"ref": "refs/tags/v1.9.9", "object": {"type": "commit", "sha": "a" * 40}}
        self.manifest = {"version": "1.9.9", "tag": "v1.9.9",
                         "base_url": "https://dl.ll.cd/proxyscene/v1.9.9",
                         "commit": "a" * 40, "release_id": 1, "published_at": "2020-01-02T03:04:05Z"}
        self.error = preflight.mirror.MirrorError

    def check(self, version="v1.10.0", overrides=None):
        # Never open sockets, even when the implementation requests an unexpected URL.
        responses = [self.latest, self.ref, self.manifest, 404, 404]
        for index, replacement in (overrides or {}).items():
            responses[index] = replacement
        with mock.patch.object(http.client, "HTTPSConnection") as connect:
            self.connect = connect
            connect.return_value.getresponse.side_effect = map(self.response, responses)
            return preflight.check_version(version)

    @staticmethod
    def response(value):
        if isinstance(value, Exception):
            return value
        if isinstance(value, int):
            status, body = value, b"{}"
        else:
            status, body = 200, value if isinstance(value, bytes) else json.dumps(value).encode()
        stream = mock.Mock()
        head = f"HTTP/1.1 {status} Status\r\nContent-Length: {len(body)}\r\n"
        if 300 <= status < 400:
            head += "Location: https://example.invalid/redirect\r\n"
        stream.makefile.return_value = io.BytesIO(head.encode() + b"\r\n" + body)
        result = http.client.HTTPResponse(stream)
        result.begin()
        return result

    def test_only_anonymous_gets_to_fixed_project(self):
        self.assertEqual(self.check(), "v1.9.9")
        github = "api.github.com"
        repo = "/repos/longlannet/proxyscene"
        expected = [(github, repo + "/releases/latest"),
                    (github, repo + "/git/ref/tags/v1.9.9"),
                    ("dl.ll.cd", "/proxyscene/latest.json"),
                    (github, repo + "/git/ref/tags/v1.10.0"),
                    (github, repo + "/releases/tags/v1.10.0")]
        requests = self.connect.return_value.request.call_args_list
        self.assertEqual(len(requests), len(expected))
        self.assertEqual(self.connect.call_count, len(expected))
        for connection, request, (host, path) in zip(self.connect.call_args_list, requests, expected):
            self.assertEqual(connection.args, (host,))
            self.assertGreater(connection.kwargs["timeout"], 0)
            self.assertEqual(request.args, ("GET", path))
            self.assertNotIn("authorization", {k.lower() for k in request.kwargs["headers"]})

    @mock.patch.dict(os.environ, {"GH_TOKEN": "github.token_fixture+/=="})
    def test_optional_token_only_reaches_fixed_github_api(self):
        self.check()
        requests = self.connect.return_value.request.call_args_list
        for connection, request in zip(self.connect.call_args_list, requests):
            headers = request.kwargs["headers"]
            if connection.args[0] == "api.github.com":
                self.assertEqual(headers["Authorization"], "Bearer github.token_fixture+/==")
            else:
                self.assertNotIn("Authorization", headers)
        with self.assertRaises(self.error) as caught:
            self.check(overrides={0: 307})
        self.assertEqual(self.connect.call_count, 1)
        self.assertNotIn("token_fixture", str(caught.exception))

    def test_invalid_token_fails_without_disclosure(self):
        for token in ("secret\r\nX-Other: value", "secret ", "secret" * 1000):
            with (mock.patch.dict(os.environ, {"GH_TOKEN": token}),
                  mock.patch.object(http.client, "HTTPSConnection") as connect,
                  mock.patch.object(sys, "argv", ["release_preflight.py", "--version", "v1.10.0"]),
                  mock.patch.object(sys, "stderr", new_callable=io.StringIO) as output):
                self.assertEqual(preflight.main(), 1)
                connect.assert_not_called()
                self.assertNotIn("secret", output.getvalue())

    def test_canonical_candidate_before_network(self):
        for bad in (None, "latest", "1.10.0", "v1.10", "v1.10.0.1", "v1.10.0-rc1", "v1.10.0+meta",
                    "v01.10.0", "v1.010.0", "v1.10.00", "v1.10.０", "v1.10.0\n", "v1.10.0/foo",
                    "v" + "9" * 124 + ".0.0"):
            with self.subTest(version=bad):
                with self.assertRaises(self.error):
                    self.check(bad)
                self.connect.assert_not_called()
        self.assertEqual(self.check("v" + "9" * 123 + ".0.0"), "v1.9.9")

    def test_strict_numeric_order(self):
        for version in ("v0.99.99", "v1.8.11", "v1.9.8", "v1.9.9"):
            with self.subTest(version=version), self.assertRaisesRegex(self.error, "must be newer"):
                self.check(version)
        for version in ("v1.9.10", "v1.10.0", "v2.0.0"):
            with self.subTest(version=version):
                self.assertEqual(self.check(version), "v1.9.9")

    def test_github_requires_stable_immutable_release(self):
        for field, value in (("immutable", False), ("immutable", 1), ("draft", True),
                             ("draft", 0), ("prerelease", True), ("tag_name", "v1.09.9"),
                             ("published_at", "2020-02-31T00:00:00Z"), ("id", True), ("id", 0)):
            with self.subTest(field=field, value=value), self.assertRaises(self.error):
                self.check(overrides={0: {**self.latest, field: value}})

    def test_requires_direct_matching_tag_ref(self):
        for change in ({"ref": "refs/heads/main"}, {"ref": "refs/tags/v1.9.8"}, {"object": None},
                       {"object": {"type": "tag", "sha": "a" * 40}},
                       {"object": {"type": "commit", "sha": "short"}}):
            with self.subTest(change=change), self.assertRaises(self.error):
                self.check(overrides={1: {**self.ref, **change}})

    def test_exact_mirror_identity(self):
        for field, value in (("version", "1.9.8"), ("tag", "v1.9.8"), ("tag", "v2.0.0"),
                             ("base_url", "https://example.invalid/v1.9.9"), ("commit", "b" * 40),
                             ("release_id", 2), ("release_id", True), ("release_id", 1.0),
                             ("published_at", "2020-01-02T03:04:06Z"), ("extra", True)):
            with self.subTest(field=field, value=value), self.assertRaisesRegex(self.error, "disagrees"):
                self.check(overrides={2: {**self.manifest, field: value}})
        for field in self.manifest:
            with self.subTest(missing=field), self.assertRaises(self.error):
                self.check(overrides={2: {k: v for k, v in self.manifest.items() if k != field}})

    def test_invalid_or_ambiguous_json(self):
        for body in (b"", b"[]", b"\xff", b"{}{}", b'{"x":NaN}', b'{"tag":null,"tag":null}',
                     b"[" * 2000 + b"]" * 2000, b" " * (preflight.mirror.MAX_METADATA_BYTES + 1)):
            with self.subTest(body=body[:32]), self.assertRaises(self.error):
                self.check(overrides={2: body})

    def test_each_endpoint_fails_closed(self):
        for index in range(5):
            failures = (200 if index >= 3 else 404, 301, 302, 307, 403, 429, 500,
                        TimeoutError(), OSError(), http.client.IncompleteRead(b""))
            for failure in failures:
                with self.subTest(index=index, failure=failure), self.assertRaises(self.error):
                    self.check(overrides={index: failure})


if __name__ == "__main__":
    unittest.main()
