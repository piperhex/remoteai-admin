"""Verify interval semantics without requiring access to a Docker host."""

import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import relay_metrics as metrics


class RelayMetricsTests(unittest.TestCase):
    def test_service_reads_only_the_selected_running_namespace(self):
        with tempfile.TemporaryDirectory() as root:
            process = Path(root) / "42"
            (process / "net").mkdir(parents=True)
            (process / "ns").mkdir()
            (process / "ns/net").touch()
            (process / "net/snmp").write_text(
                "Udp: InDatagrams InErrors RcvbufErrors OutDatagrams SndbufErrors\n"
                "Udp: 40 7 5 22 3\n")
            with patch.object(metrics, "Path", return_value=Path(root)), \
                    patch.object(metrics, "capture", side_effect=["only", "42"]) as query:
                reading = metrics.service_reading("local", "desktop-turn")
            self.assertEqual(reading.counters["RcvbufErrors"], 5)
            self.assertIn("label=com.docker.compose.project=local", query.call_args_list[0].args[0])
            self.assertIn("label=com.docker.compose.service=desktop-turn", query.call_args_list[0].args[0])
            self.assertEqual(query.call_args_list[1].args[0],
                             ["docker", "inspect", "--format", "{{.State.Pid}}", "only"])
        for replies in [[""], ["one\ntwo"], ["one", "0"]]:
            with patch.object(metrics, "capture", side_effect=replies):
                self.assertIsNone(metrics.service_reading("local", "admin-go"))

    def test_udp_and_public_network_only(self):
        with tempfile.TemporaryDirectory() as root:
            net = Path(root)
            (net / "snmp").write_text(
                "Tcp: InErrors\nTcp: 999\n"
                "Udp: InDatagrams InErrors NoPorts RcvbufErrors OutDatagrams SndbufErrors\n"
                "Udp: 40 7 1 5 22 3\n")
            self.assertEqual(metrics.udp_counters(net)["RcvbufErrors"], 5)
            (net / "snmp6").write_text("Udp6InDatagrams 11\nUdp6RcvbufErrors 7\n")
            self.assertEqual(metrics.udp_counters(net), dict(
                InDatagrams=51, InErrors=7, RcvbufErrors=12, OutDatagrams=22, SndbufErrors=3))
            (net / "dev").write_text(" veth0: 988 0 0 0 0 0 0 0 400 0 0 0\n"
                                     " eth0: 10 2 0 3 0 0 0 0 123 0 0 4\n")
            self.assertEqual(metrics.interface_counters(net, "eth0"),
                             dict(rx_bytes=10, rx_drops=3, tx_bytes=123, tx_drops=4))
            with self.assertRaises(ValueError):
                metrics.interface_counters(net, "eth")

    def test_rates_use_measured_elapsed_and_optional_capacity(self):
        before = metrics.Reading("nic", 1, dict(tx_bytes=20, rx_bytes=42))
        after = metrics.Reading("nic", 3.5, dict(tx_bytes=3125020, rx_bytes=42))
        self.assertNotIn("egress_percent", metrics.delta(before, after))
        report = metrics.delta(before, after, 20)
        self.assertEqual((report["tx_bps"], report["rx_bps"], report["egress_percent"]), (10_000_000, 0, 50))

    def test_restart_or_counter_reset_never_fabricates_a_spike(self):
        a = metrics.Reading("a", 1, {"InErrors": 19})
        self.assertEqual(metrics.delta(a, None), {"state": "unavailable"})
        for b in [None, metrics.Reading("b", 0, {"InErrors": 1}), metrics.Reading("a", 0, {"InErrors": 20}), a]:
            self.assertEqual(metrics.delta(b, a), {"state": "reset"})

    def test_mixed_intervals_omit_identity(self):
        options = metrics.argparse.Namespace(project="private", interface="eth0", egress_mbps=None, count=1, interval=10)
        readings = [{"host": metrics.Reading("private-net", t, {"InErrors": t}), "desktop-turn": None}
                    for t in (1, 11)]
        with patch.object(metrics, "sample", side_effect=readings), patch.object(metrics.time, "sleep"), \
                patch("sys.stdout", new_callable=io.StringIO) as output:
            metrics.stream(options)
        self.assertNotIn("private", output.getvalue())
        data = json.loads(output.getvalue())
        self.assertEqual(data["host"]["InErrors"], 10)
        self.assertEqual(data["desktop-turn"]["state"], "unavailable")
        self.assertIn("utc", data)


if __name__ == "__main__":
    unittest.main()
