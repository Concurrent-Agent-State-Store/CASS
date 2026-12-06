import time
import unittest

import cass_client
from cass_client import BadRequest, CassClient, NotSent, StrategyMismatch, Unknown
from stubs import FakeCass, free_port


def started(test, node):
    node.start()
    test.addCleanup(node.stop)
    return node


class StatusMappingTest(unittest.TestCase):
    def client_for(self, handler):
        node = started(self, FakeCass(handler))
        return CassClient([node.base], timeout_s=2.0), node

    def test_200_returns_the_json_body(self):
        client, _ = self.client_for(lambda m, p, b: (200, {}, {"value": "3", "version": 3}))
        self.assertEqual(client.request("GET", "/kv/k0"), {"value": "3", "version": 3})

    def test_400_fails_loudly(self):
        client, _ = self.client_for(lambda m, p, b: (400, {}, {"error": "invalid key"}))
        with self.assertRaisesRegex(BadRequest, "invalid key"):
            client.request("GET", "/kv/k0")

    def test_other_4xx_fails_loudly(self):
        for status in (404, 405):
            client, _ = self.client_for(lambda m, p, b, s=status: (s, {}, {}))
            with self.assertRaises(BadRequest):
                client.request("GET", "/kv/k0")

    def test_5xx_is_unknown(self):
        client, _ = self.client_for(lambda m, p, b: (503, {}, {"error": "down"}))
        with self.assertRaises(Unknown):
            client.request("POST", "/kv/k0/put", {"value": "1", "requestId": "r"})

    def test_dropped_connection_is_unknown(self):
        client, _ = self.client_for(lambda m, p, b: None)
        with self.assertRaises(Unknown):
            client.request("POST", "/kv/k0/put", {"value": "1", "requestId": "r"})

    def test_no_response_before_timeout_is_unknown(self):
        def slow(m, p, b):
            time.sleep(0.6)
            return 200, {}, {}

        node = started(self, FakeCass(slow))
        with self.assertRaises(Unknown):
            CassClient([node.base], timeout_s=0.2).request("GET", "/kv/k0")

    def test_connection_refused_is_not_sent(self):
        client = CassClient(["http://127.0.0.1:%d" % free_port()], timeout_s=1.0)
        with self.assertRaises(NotSent):
            client.request("POST", "/kv/k0/put", {"value": "1", "requestId": "r"})

    def test_non_json_200_is_unknown(self):
        node = started(self, FakeCass(lambda m, p, b: (200, {}, [1, 2])))
        with self.assertRaises(Unknown):
            CassClient([node.base]).request("GET", "/kv/k0")


class Redirect421Test(unittest.TestCase):
    def test_follows_x_owner_given_as_host_and_port(self):
        owner = started(self, FakeCass(lambda m, p, b: (200, {}, {"value": "9", "version": 9})))
        front = started(self, FakeCass(lambda m, p, b: (421, {"X-Owner": "127.0.0.1:%d" % owner.port}, {"error": "misrouted"})))
        got = CassClient([front.base]).request("GET", "/kv/k0")
        self.assertEqual(got["version"], 9)
        self.assertEqual(len(front.requests), 1)
        self.assertEqual(len(owner.requests), 1)

    def test_follows_x_owner_given_as_url_and_resends_the_body(self):
        owner = started(self, FakeCass(lambda m, p, b: (200, {}, {"result": "committed", "version": 1})))
        front = started(self, FakeCass(lambda m, p, b: (421, {"X-Owner": owner.base}, {"error": "misrouted"})))
        body = {"value": "1", "requestId": "r"}
        CassClient([front.base]).request("POST", "/kv/k0/put", body)
        self.assertEqual(owner.requests[-1], ("POST", "/kv/k0/put", body))

    def test_421_without_owner_header_fails_loudly(self):
        node = started(self, FakeCass(lambda m, p, b: (421, {}, {"error": "misrouted"})))
        with self.assertRaises(BadRequest):
            CassClient([node.base]).request("GET", "/kv/k0")

    def test_redirect_loop_is_cut_off(self):
        node = started(self, FakeCass())
        node._handler = lambda m, p, b: (421, {"X-Owner": node.base}, {"error": "misrouted"})
        with self.assertRaises(BadRequest):
            CassClient([node.base]).request("GET", "/kv/k0")


class NodeRotationTest(unittest.TestCase):
    def test_rotate_moves_to_the_next_node(self):
        a = started(self, FakeCass(lambda m, p, b: (200, {}, {"value": "a", "version": 1})))
        b = started(self, FakeCass(lambda m, p, b: (200, {}, {"value": "b", "version": 2})))
        client = CassClient([a.base, b.base])
        self.assertEqual(client.request("GET", "/kv/k0")["value"], "a")
        client.rotate()
        self.assertEqual(client.request("GET", "/kv/k0")["value"], "b")
        client.rotate()
        self.assertEqual(client.request("GET", "/kv/k0")["value"], "a")


class KeyPathTest(unittest.TestCase):
    def test_valid_keys(self):
        self.assertEqual(cass_client.kv_path("k0"), "/kv/k0")
        self.assertEqual(cass_client.kv_path("a.b:c_d-1", "/put"), "/kv/a.b:c_d-1/put")

    def test_invalid_keys_are_rejected_before_sending(self):
        for bad in (".", "..", "", "a/b", "a b", "x" * 129, "k?x", "k0\n"):
            with self.assertRaises(ValueError, msg=repr(bad)):
                cass_client.kv_path(bad)


class StartupCheckTest(unittest.TestCase):
    def test_matching_strategy_passes(self):
        a = started(self, FakeCass(strategy="occ"))
        b = started(self, FakeCass(strategy="occ"))
        cass_client.check_nodes([a.base, b.base], "occ")

    def test_any_mismatching_node_refuses_to_run(self):
        a = started(self, FakeCass(strategy="occ"))
        b = started(self, FakeCass(strategy="baseline"))
        with self.assertRaisesRegex(StrategyMismatch, "baseline"):
            cass_client.check_nodes([a.base, b.base], "occ")

    def test_unreachable_node_fails_loudly(self):
        with self.assertRaises(NotSent):
            cass_client.check_nodes(["http://127.0.0.1:%d" % free_port()], "occ", timeout_s=1.0)


class BaseUrlTest(unittest.TestCase):
    def test_non_http_scheme_is_rejected(self):
        with self.assertRaises(ValueError):
            CassClient(["file:///etc/passwd"])


if __name__ == "__main__":
    unittest.main()
