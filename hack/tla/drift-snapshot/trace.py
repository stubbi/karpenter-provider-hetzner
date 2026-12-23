#!/usr/bin/env python3
"""Prints a TLC counterexample from out/NAME.txt one step per line.

    python3 trace.py NAME
"""
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).parent
KEYS = ["apiUp", "valid", "snap", "fetchedAge", "viewAge", "failures", "retryIn",
        "rq", "rqElapsed", "lk", "lkReq", "lkAge", "pc", "tgt", "viol"]


def field(s, name):
    m = re.search(r"/\\ " + name + r" = (.*?)(?=\n/\\ |\n\n|\Z)", s, re.S)
    return re.sub(r"\s+", " ", m.group(1)).strip() if m else ""


def main(name):
    t = (ROOT / "out" / (name + ".txt")).read_text()
    verdict = re.search(r"(Invariant \w+ is violated|Temporal properties were violated|"
                        r"Action property \w+ is violated|No error has been found)", t)
    print("==", name, "->", verdict.group(1) if verdict else "no verdict")
    for i, s in enumerate(re.split(r"\nState \d+: ", t)[1:], 1):
        action = re.match(r"<(\w+)", s)
        action = action.group(1) if action else s.split("\n", 1)[0][:30]
        vals = " ".join(f"{k}={field(s, k)}" for k in KEYS if field(s, k))
        print(f"{i:3} {action:15} {vals}")


if __name__ == "__main__":
    for n in sys.argv[1:]:
        main(n)
