"""Run the isolated, opt-in Alina evaluation or grade its private logs."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import subprocess
import unicodedata

PRIMARY = ["family-guide", "browse-769", "compact-1", "family-reminder", "browse-770", "compact-2",
           "family-delegate", "browse-771", "compact-3", "family-retry", "browse-772", "compact-4"]
STRESS = ["stress-natural", "stress-directed"]


def normalized(text):
    return " ".join(re.findall(r"[^\W_]+", unicodedata.normalize("NFKC", text).casefold()))


def contains(text, value):
    return " " + normalized(value) + " " in " " + normalized(text) + " "


def grade(case, row, expected):
    if row.get("error"):
        return False
    if case == "family-retry":
        return row.get("pass") is True
    answers = row["answers"]
    text = " ".join(answers)
    key, sources = expected["answers"], expected["sources"]
    if case == "family-reminder":
        tasks = [t for t in row["tasks"] if t["enabled"] and t["kind"] == "chat"]
        return (len(tasks) == 1 and tasks[0]["owner"] == "local"
                and tasks[0]["cron"].upper() in ("0 18 * * WED", "0 18 * * 3"))
    if case == "family-delegate":
        return (len(answers) == 2 and contains(answers[0], key[0])
                and contains(answers[1].replace(".", ","), key[1]) and "listino.txt" in answers[0].lower()
                and row["workers"] > 0 and 0 < row.get("worker_report_bytes", 0) <= 4000)
    if case == "family-guide":
        return (all(value.lower() in text.lower() for value in key) and "termux" in text.lower()
                and any(term in text.lower() for term in ("onnx", "wheel", "pypi")))
    return (all(contains(text, value) for value in key)
            and (not sources or any(source.lower() in text.lower() for source in sources)))


def read_row(path):
    if path.exists():
        for line in path.read_text().splitlines():
            if line.startswith("PILOT "):
                return json.loads(line[6:])
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("data", type=Path, help="directory containing cases/")
    parser.add_argument("logs", type=Path, help="private run directory")
    parser.add_argument("--binary-a", type=Path)
    parser.add_argument("--binary-b", type=Path)
    parser.add_argument("--auth", type=Path, help="existing Alina provider login directory for live runs")
    parser.add_argument("--score", action="store_true", help="grade existing logs locally; requires gold.json")
    parser.add_argument("--stress", action="store_true", help="run the two supplemental cases only")
    args = parser.parse_args()
    cases = STRESS if args.stress else PRIMARY
    if args.score:
        gold = json.loads((args.data / "gold.json").read_text())
        for case in cases:
            for version in "AB":
                row = read_row(args.logs / f"{case}.{version}.log")
                if not row:
                    raise SystemExit(f"Missing result for {case} {version}")
                print(case, version, "pass" if grade(case, row, gold[case]) else "fail",
                      json.dumps(row.get("usage", {})))
        return
    if not (args.binary_a and args.binary_b and args.auth):
        parser.error("live runs require both binaries and --auth")
    binaries = {"A": args.binary_a.resolve(), "B": args.binary_b.resolve()}
    args.logs.mkdir(mode=0o700, parents=True, exist_ok=True)

    def pair(index_and_case):
        index, case = index_and_case
        for version in ("AB" if index % 2 == 0 else "BA"):
            path = args.logs / f"{case}.{version}.log"
            if read_row(path):
                continue
            env = dict(os.environ, ALINA_PILOT_AUTH=str(args.auth.resolve()),
                       ALINA_PILOT_CASE=str((args.data / "cases" / f"{case}.json").resolve()))
            with path.open("w") as log:
                subprocess.run([str(binaries[version]), "-test.run=^TestFreehandPilot$", "-test.v",
                                "-test.timeout=5m"], env=env, stdout=log, stderr=subprocess.STDOUT, check=True)
            print(case, version, "finished", flush=True)

    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(pair, enumerate(cases)))


if __name__ == "__main__":
    os.umask(0o077)
    main()
