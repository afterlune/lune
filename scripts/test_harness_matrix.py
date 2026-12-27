import copy
import unittest

from harness_matrix import compare, template


class Comparisons(unittest.TestCase):
    def setUp(self):
        self.spec = {"contract": "fixture", "timeoutSeconds": 60, "tokenBudget": 1000,
                     "cases": [{"id": str(i), "group": "recovery" if i < 2 else "fix"} for i in range(20)]}
        self.run = template(self.spec)
        self.run.update(harness="test", build="fixture", model="fixture")
        for i, row in enumerate(self.run["cases"]):
            row.update(status="passed", durationMs=i+1, tokens=20, uncachedInput=12, firstPass=True,
                       interventions=0, violations=0, duplicateEffects=0)

    def test_cost_includes_failure_and_missing_usage_stays_unknown(self):
        self.run["cases"][0].update(status="failed", firstPass=False, interventions=1)
        score = compare([self.run], self.spec)["scores"][0]
        self.assertEqual(score["tokensPerPass"], 400 / 19)
        self.assertEqual(score["uncachedInputPerPass"], 240 / 19)
        self.assertEqual(score["recoverySuccessRate"], .5)
        self.assertEqual(score["p95Ms"], 19)
        self.assertEqual(score["interventions"], 1)
        self.run["cases"][1].update(uncachedInput=None, durationMs=None, firstPass=None)
        score = compare([self.run], self.spec)["scores"][0]
        for field in ("uncachedInputPerPass", "p95Ms", "firstPassRate"):
            self.assertIsNone(score[field])

    def test_compare_common_tasks_only(self):
        second = copy.deepcopy(self.run)
        second["harness"] = "another"
        second["cases"][0] = {"id": "0", "status": "unsupported"}
        a, b = compare([self.run, second], self.spec)["scores"]
        self.assertEqual(a["tested"], 19)
        self.assertEqual(a["groups"], b["groups"])
        self.assertEqual(b["unsupported"], ["0"])
        self.assertEqual(b["passed"], 19)

    def test_unmeasured_capability_is_not_a_failure_or_a_missing_feature(self):
        partial = copy.deepcopy(self.run)
        partial["cases"][1] = {"id": "1", "status": "not_run"}
        result = compare([self.run, partial], self.spec)
        self.assertNotIn("1", result["sharedCases"])
        score = result["scores"][1]
        self.assertEqual(score["notRun"], ["1"])
        self.assertEqual(score["unsupported"], [])
        self.assertEqual(score["passRate"], 1)

    def test_reject_mixed_or_incomplete_evidence(self):
        for change in ({"kind": "offline"}, {"tokenBudget": 10}, {"contract": "different"},
                       {"reasoning": "other"}, {"model": "other"}, {"cases": self.run["cases"][1:]},
                       {"cases": self.run["cases"] + self.run["cases"][:1]}):
            with self.assertRaises(ValueError):
                compare([self.run, {**self.run, **change}], self.spec)
        for change in ({"violations": 1}, {"duplicateEffects": 1}, {"tokens": 1001},
                       {"uncachedInput": 21}, {"durationMs": 60001}, {"tokens": -1},
                       {"status": "unsupported"}, {"status": "failed"}, {"exitCode": 7},
                       {"missingFeedback": True}, {"verified": False}):
            second = copy.deepcopy(self.run)
            second["cases"][0].update(change)
            with self.assertRaises(ValueError):
                compare([self.run, second], self.spec)


if __name__ == "__main__":
    unittest.main()
