"""Issue #148: shared adversarial corpus and deterministic property tests.

The property generators use only the standard library so this module runs
completely offline with bare Python 3 as well as under pytest. When the
protobuf runtime is not installed in a minimal sandbox, the scrub module is
loaded directly with tiny descriptor stubs; the production code path is still
exercised unchanged.
"""

from __future__ import annotations

import importlib.util
import json
import random
import sys
import types
import unittest
from pathlib import Path
from types import SimpleNamespace
from typing import Any

_HERE = Path(__file__).resolve()
_SDK_SRC = _HERE.parents[1] / "src"
_CORPUS_PATH = _HERE.parents[3] / "redact" / "testdata" / "adversarial_scrub_corpus.json"
_PLACEHOLDER = "[redacted]"
_STREAMING_KIND = 2


def _load_scrub_module() -> Any:
    if str(_SDK_SRC) not in sys.path:
        sys.path.insert(0, str(_SDK_SRC))
    try:
        from nib_harness_sdk import scrub as module

        return module
    except ModuleNotFoundError:
        return _load_direct_scrub_module()


def _load_direct_scrub_module() -> Any:
    descriptor = types.ModuleType("google.protobuf.descriptor")
    descriptor.FieldDescriptor = SimpleNamespace(TYPE_STRING=9, TYPE_BYTES=12)
    pb2 = types.ModuleType("nib.harness.v2.harness_pb2")
    for name in (
        "SESSION_EVENT_KIND_ASSISTANT_MESSAGE",
        "SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA",
        "SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA",
        "SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA",
        "SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT",
        "SESSION_EVENT_KIND_TOOL_EXECUTION_START",
        "SESSION_EVENT_KIND_SESSION_WARNING",
    ):
        setattr(pb2, name, 2)
    pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA = 1
    pb2.SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA = 3
    pb2.SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA = 6
    pb2.SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT = 9
    names = (
        "event_id",
        "message_id",
        "tool_call_id",
        "tool_name",
        "subagent_name",
        "text",
        "error_message",
        "arguments_json",
        "result_json",
        "raw_sdk_event_json",
    )
    pb2.SessionEvent = type(
        "SessionEvent",
        (),
        {"DESCRIPTOR": SimpleNamespace(fields_by_name={name: None for name in names})},
    )
    for name, module in (
        ("google", types.ModuleType("google")),
        ("google.protobuf", types.ModuleType("google.protobuf")),
        ("google.protobuf.descriptor", descriptor),
        ("nib", types.ModuleType("nib")),
        ("nib.harness", types.ModuleType("nib.harness")),
        ("nib.harness.v2", types.ModuleType("nib.harness.v2")),
        ("nib.harness.v2.harness_pb2", pb2),
    ):
        sys.modules.setdefault(name, module)
    spec = importlib.util.spec_from_file_location(
        "_offline_nib_scrub", _SDK_SRC / "nib_harness_sdk" / "scrub.py"
    )
    if spec is None or spec.loader is None:
        raise RuntimeError("cannot load nib_harness_sdk scrub module")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


SCRUB = _load_scrub_module()
_JSON_FIELDS = ("arguments_json", "result_json", "raw_sdk_event_json")


def _load_corpus() -> dict[str, Any]:
    return json.loads(_CORPUS_PATH.read_text(encoding="utf-8"))


def _make_scrubber(secrets: list[str]):
    ordered = sorted({secret for secret in secrets if secret}, key=len, reverse=True)

    def scrub(text: str) -> str:
        for secret in ordered:
            text = text.replace(secret, _PLACEHOLDER)
        return text

    return scrub


def _fake_event(**values: Any) -> SimpleNamespace:
    event = SimpleNamespace(
        kind=_STREAMING_KIND,
        text="",
        error_message="",
        arguments_json=b"",
        result_json=b"",
        raw_sdk_event_json=b"",
    )
    event.__dict__.update(values)
    return event


def _collect_strings(value: Any, found: set[str]) -> None:
    if isinstance(value, str):
        found.add(value)
        return
    if isinstance(value, list):
        for item in value:
            _collect_strings(item, found)
        return
    if isinstance(value, dict):
        for key, item in value.items():
            if isinstance(key, str):
                found.add(key)
            _collect_strings(item, found)


def _assert_common(test: unittest.TestCase, vector: dict[str, Any], out: str) -> None:
    out.encode("utf-8")
    for needle in vector.get("must_not_contain", []):
        test.assertNotIn(needle, out, f"{vector['id']} leaked {needle!r}")
    for needle in vector.get("must_contain", []):
        test.assertIn(needle, out, f"{vector['id']} missing {needle!r}")
    for number in vector.get("must_contain_numbers", []):
        test.assertIn(number, out, f"{vector['id']} lost number {number!r}")
    if "expected" in vector:
        test.assertEqual(out, vector["expected"], vector["id"])


class _RawNumber:
    def __init__(self, token: str) -> None:
        self.token = token


_PROPERTY_NUMBERS = (
    "1.2345678901234567890123456789",
    "9007199254740993",
    "1e-308",
    "-2.2250738585072014e-308",
    "-9007199254740993",
    "0",
    "1.0",
)
_PROPERTY_CHARS = (
    "a",
    "Z",
    "0",
    " ",
    '"',
    "\\",
    "\x00",
    "\n",
    "汉",
    "🙂",
    "\ud800",
    "\udfff",
)


def _pick_property_chars(rng: random.Random, count: int) -> list[str]:
    parts: list[str] = []
    for _ in range(count):
        char = rng.choice(_PROPERTY_CHARS)
        # Keep surrogates lone: adjacent high+low surrogate code units would be
        # recombined into one astral code point by JSON unescaping.
        if (
            parts
            and "\ud800" <= parts[-1] <= "\udbff"
            and "\udc00" <= char <= "\udfff"
        ):
            char = "x"
        parts.append(char)
    return parts


def _random_text(rng: random.Random, *, secret: str | None = None) -> str:
    parts = _pick_property_chars(rng, rng.randint(0, 5))
    if secret is not None:
        parts.insert(rng.randint(0, len(parts)), secret)
    return "".join(parts)


def _random_json_value(
    rng: random.Random, depth: int, secret: str
) -> Any:
    if depth <= 0:
        pick = rng.randrange(6)
    else:
        pick = rng.randrange(8)
    if pick == 0:
        return _random_text(rng, secret=secret)
    if pick == 1:
        return _random_text(rng)
    if pick == 2:
        return rng.choice((True, False, None))
    if pick in (3, 4):
        return _RawNumber(rng.choice(_PROPERTY_NUMBERS))
    if pick == 5:
        return _RawNumber(str(rng.randint(0, 3)))
    if pick == 6:
        return [
            _random_json_value(rng, depth - 1, secret)
            for _ in range(rng.randint(0, 3))
        ]
    keys = [f"k{index}-{rng.randint(0, 99)}" for index in range(rng.randint(0, 3))]
    return {
        key: _random_json_value(rng, depth - 1, secret)
        for key in keys
    }


def _encode_raw_json(value: Any) -> str:
    if isinstance(value, _RawNumber):
        return value.token
    if isinstance(value, bool):
        return "true" if value else "false"
    if value is None:
        return "null"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, str):
        return json.dumps(value, ensure_ascii=True)
    if isinstance(value, list):
        return "[" + ",".join(_encode_raw_json(item) for item in value) + "]"
    if isinstance(value, dict):
        pairs = [
            json.dumps(key, ensure_ascii=True) + ":" + _encode_raw_json(item)
            for key, item in value.items()
        ]
        return "{" + ",".join(pairs) + "}"
    raise TypeError(type(value))


def _expected_value(value: Any, scrub) -> Any:
    if isinstance(value, _RawNumber):
        return value
    if isinstance(value, bool) or value is None:
        return value
    if isinstance(value, int):
        return value
    if isinstance(value, str):
        return scrub(value)
    if isinstance(value, list):
        return [_expected_value(item, scrub) for item in value]
    if isinstance(value, dict):
        return {
            key: _expected_value(item, scrub)
            for key, item in value.items()
        }
    raise TypeError(type(value))


def _collect_raw_numbers(value: Any, tokens: set[str]) -> None:
    if isinstance(value, _RawNumber):
        tokens.add(value.token)
        return
    if isinstance(value, list):
        for item in value:
            _collect_raw_numbers(item, tokens)
        return
    if isinstance(value, dict):
        for item in value.values():
            _collect_raw_numbers(item, tokens)


def _matches_expected(decoded: Any, expected: Any) -> bool:
    if isinstance(expected, _RawNumber):
        return decoded == expected.token
    if isinstance(expected, bool) or expected is None:
        return decoded is expected
    if isinstance(expected, int):
        return decoded == expected and not isinstance(decoded, bool)
    if isinstance(expected, str):
        return decoded == expected
    if isinstance(expected, list):
        return isinstance(decoded, list) and len(decoded) == len(expected) and all(
            _matches_expected(item, target)
            for item, target in zip(decoded, expected)
        )
    if isinstance(expected, dict):
        return isinstance(decoded, dict) and decoded.keys() == expected.keys() and all(
            _matches_expected(decoded[key], target)
            for key, target in expected.items()
        )
    return False


class AdversarialCorpusTests(unittest.TestCase):
    def test_corpus_json_vectors(self) -> None:
        corpus = _load_corpus()
        vectors = [v for v in corpus["vectors"] if v["mode"] == "json"]
        self.assertGreaterEqual(len(vectors), 8)
        for vector in vectors:
            with self.subTest(vector=vector["id"]):
                scrubber = _make_scrubber(vector.get("secrets", []))
                out = SCRUB.scrub_json_value_only(scrubber, vector["input"])
                _assert_common(self, vector, out)
                decoded = json.loads(out)
                found: set[str] = set()
                _collect_strings(decoded, found)
                for expected in vector.get("decoded_must_contain", []):
                    self.assertIn(expected, found, vector["id"])

    def test_corpus_text_vectors_are_utf8_encodable_and_scrubbed(self) -> None:
        corpus = _load_corpus()
        vectors = [v for v in corpus["vectors"] if v["mode"] == "text"]
        self.assertGreaterEqual(len(vectors), 3)
        for vector in vectors:
            with self.subTest(vector=vector["id"]):
                scrubber = _make_scrubber(vector.get("secrets", []))
                event = _fake_event(text=vector["input"])
                SCRUB.scrub_session_event(scrubber, event, 0)
                _assert_common(self, vector, event.text)

    def test_corpus_truncate_vectors_scrub_before_truncate(self) -> None:
        corpus = _load_corpus()
        vectors = [v for v in corpus["vectors"] if v["mode"] == "truncate"]
        self.assertGreaterEqual(len(vectors), 4)
        for vector in vectors:
            with self.subTest(vector=vector["id"]):
                scrubber = _make_scrubber(vector.get("secrets", []))
                event = _fake_event(error_message=vector["input"])
                SCRUB.scrub_session_event(scrubber, event, vector["max_bytes"])
                out = event.error_message
                _assert_common(self, vector, out)
                self.assertLessEqual(
                    len(out.encode("utf-8")), vector["max_output_bytes"]
                )


class DeterministicPropertyTests(unittest.TestCase):
    def test_property_scrub_json_invariants(self) -> None:
        rng = random.Random(148)
        for iteration in range(200):
            secret = f"sk-prop-{rng.getrandbits(64):016x}-secret"
            quoted_secret = f'tok"en\\slash-{rng.getrandbits(48):012x}'
            secrets = [secret, quoted_secret]
            scrubber = _make_scrubber(secrets)
            value = _random_json_value(rng, 3, secret)
            if rng.random() < 0.5:
                value = {"quoted": quoted_secret, "value": value}
            raw = _encode_raw_json(value)
            out = SCRUB.scrub_json_value_only(scrubber, raw)
            with self.subTest(iteration=iteration):
                encoded = out.encode("utf-8")
                self.assertEqual(encoded.decode("utf-8"), out)
                decoded = json.loads(out, parse_float=str, parse_int=str)
                expected = _expected_value(value, scrubber)
                self.assertTrue(_matches_expected(decoded, expected))
                for item in secrets:
                    self.assertNotIn(item, out)
                self.assertNotIn(secret, out)
                self.assertNotIn(quoted_secret, out)
                used_numbers: set[str] = set()
                _collect_raw_numbers(value, used_numbers)
                for number in used_numbers:
                    self.assertIn(number, out)

    def test_property_scrub_and_truncate_utf8_invariants(self) -> None:
        rng = random.Random(149)
        for iteration in range(250):
            secret = f"sk-trunc-{rng.getrandbits(64):016x}"
            max_bytes = rng.choice((0, 1, 2, 3, 4, 7, 11, 17, 34, 64))
            text = _random_text(rng, secret=secret) + "".join(
                rng.choice(("汉", "🙂", "\ud800", "\udfff", "x"))
                for _ in range(rng.randint(0, 12))
            )
            scrubber = _make_scrubber([secret])
            event = _fake_event(error_message=text, text=text)
            SCRUB.scrub_session_event(scrubber, event, max_bytes)
            for value in (event.error_message, event.text):
                with self.subTest(iteration=iteration, max_bytes=max_bytes):
                    encoded = value.encode("utf-8")
                    self.assertEqual(encoded.decode("utf-8"), value)
                    self.assertNotIn(secret, value)
                    if max_bytes > 0:
                        self.assertLessEqual(len(encoded), max_bytes)
                    else:
                        # A non-positive limit disables truncation (matches Go SDK).
                        self.assertIn("start", value) if text.startswith("start") else None


if __name__ == "__main__":
    unittest.main()
