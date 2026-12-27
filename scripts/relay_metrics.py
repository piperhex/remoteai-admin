#!/usr/bin/env python3
"""Sample the Linux host interface and each TURN network namespace without changing Docker."""

import argparse
from dataclasses import dataclass
from datetime import datetime, timezone
import json
import math
from pathlib import Path
import time

from deployment_compose import capture
from deployment_relay import ADMIN_SERVICE, TURN_SERVICE, DeploymentError


UDP_FIELDS = ("InDatagrams", "OutDatagrams", "InErrors", "RcvbufErrors", "SndbufErrors")


@dataclass
class Reading:
    source: str
    when: float
    counters: dict


def udp_counters(directory):
    rows = [line.split()[1:] for line in (directory / "snmp").read_text().splitlines()
            if line.startswith("Udp:")]
    if len(rows) != 2 or len(rows[0]) != len(rows[1]):
        raise ValueError("Missing Linux UDP statistics")
    fields = dict(zip(*rows))
    result = {key: int(fields[key]) for key in UDP_FIELDS}
    ipv6 = directory / "snmp6"
    if ipv6.is_file():
        fields = dict(line.split() for line in ipv6.read_text().splitlines() if line.startswith("Udp6"))
        for key in UDP_FIELDS:
            result[key] += int(fields.get("Udp6" + key, 0))
    return result


def interface_counters(directory, interface):
    for line in (directory / "dev").read_text().splitlines():
        name, _, values = line.rpartition(":")
        if name.strip() == interface:
            columns = values.split()
            return {key: int(columns[index]) for key, index in
                    (("rx_bytes", 0), ("rx_drops", 3), ("tx_bytes", 8), ("tx_drops", 11))}
    raise ValueError("The selected network interface is unavailable")


def service_reading(project, service):
    # Ask only for identity and PID. Never inspect environment variables, logs or credentials.
    ids = capture(["docker", "ps", "--quiet", "--no-trunc", "--filter",
                   f"label=com.docker.compose.project={project}", "--filter",
                   f"label=com.docker.compose.service={service}"]).split()
    if len(ids) != 1:
        return None
    pid = int(capture(["docker", "inspect", "--format", "{{.State.Pid}}", ids[0]]).strip())
    if pid <= 0:
        return None
    process = Path("/proc") / str(pid)
    namespace = (process / "ns/net").stat().st_ino
    counters = udp_counters(process / "net")
    return Reading(f"{ids[0]}/{pid}/{namespace}", time.monotonic(), counters)


def sample(project, interface):
    net = Path("/proc/net")
    nic = interface_counters(net, interface)
    result = {"interface": Reading(interface, time.monotonic(), nic),
              "host": Reading("host", time.monotonic(), udp_counters(net))}
    for service in (ADMIN_SERVICE, TURN_SERVICE):
        try:
            result[service] = service_reading(project, service)
        except (OSError, KeyError, ValueError, DeploymentError):
            # Preserve the host measurement during a restart or a missing namespace.
            result[service] = None
    return result


def delta(before, after, limit_mbps=None):
    if after is None:
        return {"state": "unavailable"}
    if before is None or before.source != after.source or before.counters.keys() != after.counters.keys():
        return {"state": "reset"}
    elapsed = after.when - before.when
    values = {name: value - before.counters[name] for name, value in after.counters.items()}
    if elapsed <= 0 or any(count < 0 for count in values.values()):
        return {"state": "reset"}
    if "tx_bytes" in values:
        for direction in ("rx", "tx"):
            values[direction + "_bps"] = round(8 * values[direction + "_bytes"] / elapsed)
        if limit_mbps is not None:
            values["egress_percent"] = round(values["tx_bps"] / (limit_mbps * 10_000), 2)
    return {"interval_ms": round(elapsed * 1000), **values}


def stream(options):
    previous = sample(options.project, options.interface)
    for _ in range(options.count):
        time.sleep(options.interval)
        current = sample(options.project, options.interface)
        row = {key: delta(previous[key], value, options.egress_mbps) for key, value in current.items()}
        row["utc"] = datetime.now(timezone.utc).isoformat(timespec="milliseconds")
        print(json.dumps(row, separators=(",", ":"), allow_nan=False), flush=True)
        previous = current


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project", required=True, help="Compose project for the running relay")
    parser.add_argument("--interface", required=True, help="Host public egress interface")
    parser.add_argument("--egress-mbps", type=float, help="Provisioned outbound bandwidth in decimal Mbps")
    parser.add_argument("--interval", type=int, default=10, help="Seconds between readings")
    parser.add_argument("--count", type=int, default=6, help="Number of intervals")
    options = parser.parse_args()
    if not 1 <= options.interval <= 3600 or not 1 <= options.count <= 86400:
        parser.error("Select 1-3600 seconds and 1-86400 intervals")
    if options.egress_mbps is not None and not (math.isfinite(options.egress_mbps) and options.egress_mbps > 0):
        parser.error("Specify a positive finite egress capacity")
    try:
        stream(options)
    except (OSError, ValueError, KeyError, IndexError):
        parser.error("Could not read Linux network counters. Check the interface and run on the Docker host.")


if __name__ == "__main__":
    main()
