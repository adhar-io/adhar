#!/usr/bin/env python3
"""Give every container probe in a rendered manifest an explicit timeoutSeconds.

The kubelet's default probe timeout is ONE second, so a probe that names no
timeoutSeconds is a one-second probe. On a contended node that kills healthy
pods: harbor-database's one-second probe failed 377 times in 22 hours on a
database that was up and logging "ready to accept connections"
(TestNoProbeShipsAOneSecondTimeout). Most upstream charts render probes with no
timeout at all and expose no value to set one, so the generators that render
them call this as their LAST step.

    probe-timeouts.py [--seconds N] [--exec-seconds M] FILE...

Adds `timeoutSeconds: N` (exec probes: M) as the last key of every
liveness/readiness/startup probe BLOCK that has none, and raises one that names
less than two seconds (a chart's explicit `timeoutSeconds: 1`) to the same
value. It is a text edit, not a YAML round-trip, so comments, key order and
quoting survive, and it is idempotent: run it on a file it already fixed and
nothing changes. It leaves alone a probe that already names two seconds or
more, a probe that is `null` or `{}`, a YAML alias, and an OpenAPI schema block
(a CRD describing the probe field rather than setting one). A flow-style probe
(`livenessProbe: {httpGet: ...}`) is refused loudly rather than guessed at.

The stack-wide guard (TestNoProbeShipsAOneSecondTimeout) applies the same rule
to every package, so a generator that drops this step fails the test suite.
"""
import argparse
import re
import sys

PROBE = re.compile(r'^(\s*)(-\s+)?(liveness|readiness|startup)Probe:\s*(&\S+)?\s*(#.*)?$')
FLOW = re.compile(r'^(\s*)(-\s+)?(liveness|readiness|startup)Probe:\s*(&\S+\s*)?\{')
SCHEMA_KEYS = {'properties', 'type', 'description', 'x-kubernetes-preserve-unknown-fields'}


def fix(text, seconds, exec_seconds, name):
    lines = text.split('\n')
    out = []
    added = 0
    i = 0
    while i < len(lines):
        line = lines[i]
        if FLOW.match(line) and not line.rstrip().endswith('{}'):
            if 'timeoutSeconds' not in line:
                sys.exit('%s:%d: flow-style probe with no timeoutSeconds — set it by hand or in the chart values' % (name, i + 1))
        m = PROBE.match(line)
        if not m:
            out.append(line)
            i += 1
            continue
        indent = len(m.group(1)) + len(m.group(2) or '')
        # Collect the block: every following line indented deeper (blank and
        # comment lines inside it included).
        j = i + 1
        last = i
        child = None
        keys = []
        while j < len(lines):
            s = lines[j]
            if s.strip() == '' or s.strip().startswith('#'):
                j += 1
                continue
            ind = len(s) - len(s.lstrip())
            if ind <= indent:
                break
            if child is None:
                child = ind
            if ind == child:
                keys.append(s.strip().split(':', 1)[0])
            last = j
            j += 1
        block = lines[i:last + 1]
        if (child is None or keys == ['null'] or keys == ['{}']
                or SCHEMA_KEYS & set(keys)):
            out.extend(block)
            out.extend(lines[last + 1:j])
            i = j
            continue
        n = exec_seconds if 'exec' in keys else seconds
        if 'timeoutSeconds' in keys:
            for k, s in enumerate(block):
                tm = re.match(r'^( {%d})timeoutSeconds:\s*(\d+)\s*$' % child, s)
                if tm and int(tm.group(2)) < 2:
                    block[k] = '%stimeoutSeconds: %d' % (tm.group(1), n)
                    added += 1
            out.extend(block)
            out.extend(lines[last + 1:j])
            i = j
            continue
        out.extend(block)
        out.append(' ' * child + 'timeoutSeconds: %d' % n)
        added += 1
        out.extend(lines[last + 1:j])
        i = j
    return '\n'.join(out), added


def main():
    ap = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    ap.add_argument('--seconds', type=int, default=3, help='timeout for httpGet/tcpSocket/grpc probes (default 3)')
    ap.add_argument('--exec-seconds', type=int, default=5, help='timeout for exec probes (default 5)')
    ap.add_argument('files', nargs='+')
    a = ap.parse_args()
    if a.seconds < 2 or a.exec_seconds < 2:
        sys.exit('a probe timeout below 2 s is the bug this script exists to remove')
    for f in a.files:
        with open(f, encoding='utf-8') as fh:
            text = fh.read()
        new, added = fix(text, a.seconds, a.exec_seconds, f)
        if new != text:
            with open(f, 'w', encoding='utf-8') as fh:
                fh.write(new)
        print('probe-timeouts: %s: set %d timeoutSeconds' % (f, added))


if __name__ == '__main__':
    main()
