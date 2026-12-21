# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0
"""Validate the destination before a live runner or its VM opens a connection."""

import ipaddress
import re
import shlex
import socket
import subprocess
import sys
from urllib.parse import urlsplit


LABEL = r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?"
PRIVATE = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
SPECIAL = tuple(map(ipaddress.ip_network, ("0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15")))


def address(value, private=False):
    ip = ipaddress.IPv4Address(value)
    if (str(ip) != value or ip.is_loopback or ip.is_link_local
            or ip.is_multicast or ip.is_reserved or any(ip in net for net in SPECIAL)
            or (not private and any(ip in net for net in PRIVATE))):
        raise ValueError("unusable address")
    return value


def hostname(value):
    if re.fullmatch(r"[0-9.]+", value):
        return address(value, private=True)
    labels = value.split(".")
    if (len(labels) < 2 or len(value) > 253 or not labels[-1][:1].isalpha()
            or not all(re.fullmatch(LABEL, label, re.ASCII) for label in labels)):
        raise ValueError("invalid hostname")
    return value


def resolved(host, port, private=False):
    # Connect to the checked numeric address. A second lookup could differ.
    ips = [address(item[4][0], private) for item in
           socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)]
    if not ips:
        raise ValueError("no IPv4 address")
    return ips[0]


def pg_host(connection):
    if not connection or not connection.isprintable():
        raise ValueError("invalid connection string")
    if "://" in connection:
        url = urlsplit(connection)
        if url.scheme not in ("postgres", "postgresql") or url.port not in (None, 5432):
            raise ValueError("invalid database URL")
        return hostname(url.hostname or "")
    if "=" in connection:
        fields = dict(field.split("=", 1) for field in shlex.split(connection))
        return hostname(fields.get("host", ""))
    return hostname(connection.removesuffix(":5432"))


def container_status(url, output):
    # Container Apps returns a bare host or an HTTPS origin for publicUri.
    match = re.fullmatch(
        rf"(?:https://)?((?:{LABEL}\.)+(?:containerapps\.ru|containers\.cloud\.ru))/?",
        url, re.ASCII | re.IGNORECASE,
    )
    if not match:
        raise ValueError("invalid ingress")
    host = hostname(match[1]).lower()
    ip = resolved(host, 443)
    subprocess.run(
        ["curl", "--disable", "--silent", "--noproxy", "*", "--proto", "=https",
         "--max-time", "20", "--max-redirs", "0", "--resolve", f"{host}:443:{ip}",
         "-o", output, "-w", "%{http_code}", "--", f"https://{host}/"], check=True,
    )


if __name__ == "__main__":
    try:
        mode = sys.argv[1]
        if mode == "ipv4":
            address(sys.argv[2])
        elif mode == "pg-host":
            print(pg_host(sys.stdin.read()))
        elif mode == "pg-connect":
            ip = resolved(hostname(sys.argv[2]), 5432, private=True)
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as conn:
                conn.settimeout(5)
                conn.connect((ip, 5432))
        elif mode == "container":
            container_status(sys.argv[2], sys.argv[3])
        else:
            sys.exit(1)
    except (OSError, ValueError, UnicodeError, subprocess.SubprocessError):
        sys.exit(1)
