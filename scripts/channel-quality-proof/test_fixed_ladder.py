import importlib.util
from pathlib import Path
import unittest


spec = importlib.util.spec_from_file_location("fixed_ladder", Path(__file__).with_name("fixed-ladder.py"))
oracle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oracle)


class BufferedStartupTest(unittest.TestCase):
    def setUp(self):
        self.before = "2026-12-22T02:00:00Z"
        self.join = "2026-12-22T02:00:01Z"
        self.after = "2026-12-22T02:00:02Z"
        self.fetched = "2026-12-22T02:00:03Z"
        self.first = {"seq": 7, "videoFrames": 120, "mediaBytes": 3_000_000, "mediaSeconds": 4, "mediaSHA256": "old"}
        self.next = {"seq": 8, "videoFrames": 120, "mediaBytes": 1_500_000, "mediaSeconds": 4, "declaredDiscontinuity": True}
        self.viewer = {"segments": [self.first, self.next]}
        self.first_fetch = {"cap": 3000, "event": "segment", "seq": 7, "utc": self.fetched, "publishedAt": self.before}
        self.events = [
            {"cap": 3000, "event": "join", "utc": self.join},
            {"cap": 3000, "event": "viewer_start", "firstSegment": 7, "utc": self.after},
            self.first_fetch,
            {"cap": 3000, "event": "segment", "seq": 8, "utc": self.fetched, "publishedAt": self.after},
        ]

    def report(self, other=None):
        failures = []
        result = oracle.startup_cap(3000, self.viewer, {3000: self.viewer, 0: other or {}}, self.events, failures)
        return result, failures

    def test_allows_exactly_twice_the_cap_if_already_published(self):
        result, failures = self.report()
        self.assertEqual(failures, [])
        self.assertEqual(result["bufferedAboveCap"], [7])
        self.first["mediaBytes"] += 1
        self.assertEqual(self.report()[0]["capViolations"][0]["allowedKbps"], 6000)

    def test_same_payload_fetched_before_join_proves_age(self):
        del self.first_fetch["publishedAt"]
        self.assertTrue(self.report()[1])
        older_fetch = {"segments": [{"seq": 65, "mediaSHA256": "old", "fetchedAt": self.before}]}
        self.assertEqual(self.report(older_fetch)[1], [])

    def test_does_not_allow_new_media_above_cap_even_after_encoder_drop(self):
        self.events.append({"cap": 3000, "event": "bitrate_changed", "firstSegment": 8, "bitrateKbps": 3000, "utc": self.after})
        self.next["mediaBytes"] += 1
        result, failures = self.report()
        self.assertTrue(failures)
        self.assertEqual(result["capViolations"][0]["allowedKbps"], 3000)
        self.assertEqual(result["bitrateChanges"][0]["firstSegment"], 8)

    def test_missing_start_can_only_be_inferred_for_measured_in_cap_media(self):
        del self.events[1]
        self.events.append({"cap": 3000, "event": "bitrate_changed", "firstSegment": 7, "bitrateKbps": 3000, "utc": self.after})
        self.assertTrue(self.report()[1])
        self.first["mediaBytes"] //= 2
        result, failures = self.report()
        self.assertEqual(failures, [])
        self.assertEqual(result["startProof"], "matching-bitrate-change")

    def test_allows_one_signalled_forward_skip_and_refuses_a_replay(self):
        result, _ = self.report()
        boundary = {"before": 7, "after": 8, "videoGapSeconds": 8, "audioGapSeconds": 7.99, "sequenceGap": 0}
        self.viewer["boundaries"] = [boundary, boundary]
        self.assertEqual(oracle.playback_jumps(3000, self.viewer, self.events, result), ([boundary], [boundary]))
        self.viewer["boundaries"] = [boundary]
        boundary["videoGapSeconds"] = -4
        self.assertEqual(oracle.playback_jumps(3000, self.viewer, self.events, result), ([boundary], []))
        boundary["videoGapSeconds"] = 8
        self.next["declaredDiscontinuity"] = False
        self.assertEqual(oracle.playback_jumps(3000, self.viewer, self.events, result), ([boundary], []))


if __name__ == "__main__":
    unittest.main()
