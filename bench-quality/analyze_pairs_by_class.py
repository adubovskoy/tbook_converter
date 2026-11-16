#!/usr/bin/env python3
"""Per-class breakdown of blind pairwise verdicts on a composite book.

Usage: analyze_pairs_by_class.py pairs-dir ARM.tbook BOOK.classes.json

ARM.tbook is either arm (version 1); it only maps a source sentence to its
chapter, and chapter k is class k of BOOK.classes.json (build_hard_book.py).
Counting rules are analyze_pairs.py's: a pair is decisive only when both
presentation orders agree after de-swapping; anything else is a tie.

Per-class counts are DESCRIPTIVE: a class holds a fifth of the sample, so only
the pooled sign test (analyze_pairs.py) carries a p-value.
"""
import glob, json, sys, zipfile


def chapter_of(path):
    out = {}
    with zipfile.ZipFile(path) as z:
        names = sorted(n for n in z.namelist() if n.startswith('chapters/') and n.endswith('.json'))
        for k, n in enumerate(names):
            for para in json.loads(z.read(n))['paragraphs']:
                for s in para:
                    if s.get('src'):
                        out.setdefault(s['src'].strip(), k)
    return out


def main():
    d, arm, classes = sys.argv[1:4]
    names = [c['class'] for c in json.load(open(classes))]
    chap = chapter_of(arm)
    key = json.load(open(f'{d}/key.json'))
    la, lb, pairs = key['a_label'], key['b_label'], key['pairs']
    v = {1: {}, 2: {}}
    for o in (1, 2):
        for f in glob.glob(f'{d}/verdict-*-o{o}.json'):
            v[o].update(json.load(open(f)))

    def dewrap(sid, verdict, order):
        if verdict not in ('X', 'Y'):
            return 'tie'
        first = (verdict == 'X') if order == 1 else (verdict == 'Y')
        return lb if first == pairs[sid]['swap'] else la

    rows = {n: {la: 0, lb: 0, 'tie': 0, 'missing': 0} for n in names + ['?']}
    for sid, p in pairs.items():
        k = chap.get(p['src'].strip())
        row = rows[names[k] if k is not None and k < len(names) else '?']
        a1, a2 = v[1].get(sid), v[2].get(sid)
        if a1 is None or a2 is None:
            row['missing'] += 1
            continue
        r1, r2 = dewrap(sid, a1, 1), dewrap(sid, a2, 2)
        row[r1 if r1 == r2 and r1 != 'tie' else 'tie'] += 1

    print(f'{"class":10} {"pairs":>5} {la:>18} {lb:>18} {"tie":>5} {"decisive":>8}')
    for n, r in rows.items():
        total = r[la] + r[lb] + r['tie'] + r['missing']
        if total:
            print(f'{n:10} {total:5} {r[la]:18} {r[lb]:18} {r["tie"]:5} {r[la] + r[lb]:8}')


if __name__ == '__main__':
    main()
