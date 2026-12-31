"""Read the allocated byte column of the OpenZFS block summary."""

import subprocess

CATEGORIES = {
    "Total": "total_bytes",
    "Metadata Total": "metadata_bytes",
    "ZFS plain file": "plain_file_bytes",
    "SPA space map": "space_map_bytes",
    "SPA history": "history_bytes",
}


def parse_blocks(summary):
    usage = {}
    for line in summary.splitlines():
        fields = line.split(maxsplit=7)
        if len(fields) != 8 or fields[7] not in CATEGORIES:
            continue
        key = CATEGORIES[fields[7]]
        if key in usage:
            raise ValueError(f"duplicate block category {fields[7]}")
        usage[key] = 0 if fields[:7] == ["-"] * 7 else int(fields[3])
    missing = set(CATEGORIES.values()) - usage.keys()
    if missing:
        raise ValueError(f"missing block categories {sorted(missing)}")
    if not 0 < usage["metadata_bytes"] <= usage["total_bytes"]:
        raise ValueError("invalid pool totals")
    return usage


def block_usage(pool="graft"):
    report = subprocess.check_output(["zdb", "-bbLP", pool], text=True, timeout=60, stderr=subprocess.STDOUT)
    return parse_blocks(report)
