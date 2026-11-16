#!/usr/bin/env python3
"""Build the "hard" composite book for a translation-quality bench.

One FB2 with one section per difficulty class, each a mid-book slice of a
public-domain novel. Mid-book and lesser-known on purpose: a model (or the
judge) that has memorised a famous opening and its published translation is
not being tested on translation.

Usage:
  build_hard_book.py SRC_DIR OUT.fb2 [--sentences 130] [--start 0.45]

SRC_DIR holds Project Gutenberg plain-text files named pg<ID>.txt, e.g. from
https://gutenberg.pglaf.org/cache/epub/<ID>/pg<ID>.txt. Also writes
OUT.classes.json: [{"class":…, "work":…, "author":…, "paragraphs":…}] in
section order, which is the chapter order of the converted book.
"""
import argparse, html, json, os, re, sys

# class, Gutenberg id, work, author — what makes the slice hard.
CLASSES = [
    ('periodic', 4264, 'The Golden Bowl', 'Henry James'),            # long suspended syntax
    ('modernist', 5670, "Jacob's Room", 'Virginia Woolf'),           # fragments, free indirect speech
    ('slang', 2607, 'Psmith, Journalist', 'P. G. Wodehouse'),        # comic register, period slang
    ('irony', 555, 'The Unbearable Bassington', 'Saki'),             # epigram, understatement
    ('dialect', 2186, 'Captains Courageous', 'Rudyard Kipling'),     # eye-dialect, sea jargon
]

SENT_END = re.compile(r'[.!?]["”’\')]*(?:\s|$)')


def body(text):
    """The book between the Gutenberg start and end markers."""
    m1 = re.search(r'\*\*\* ?START OF (?:THE|THIS) PROJECT GUTENBERG[^\n]*\n', text)
    m2 = re.search(r'\*\*\* ?END OF (?:THE|THIS) PROJECT GUTENBERG', text)
    if not m1 or not m2:
        sys.exit('no Gutenberg start/end markers — truncated download?')
    return text[m1.end():m2.start()]


def paragraphs(text):
    """Unwrap hard-wrapped lines into paragraphs; drop headings and markup."""
    out = []
    for block in re.split(r'\n\s*\n', text.replace('\r\n', '\n')):
        p = ' '.join(line.strip() for line in block.split('\n') if line.strip())
        p = re.sub(r'\[Illustration[^\]]*\]', '', p)
        p = re.sub(r'(?<!\w)_|_(?!\w)', '', p)          # _italic_ markers
        p = re.sub(r'\s+', ' ', p).strip()
        if not p:
            continue
        letters = [c for c in p if c.isalpha()]
        if not letters or len(p) < 40 and not SENT_END.search(p):
            continue                                     # heading, ornament, page number
        if sum(c.isupper() for c in letters) > 0.6 * len(letters):
            continue                                     # ALL-CAPS heading
        if re.match(r'^(chapter|book|part|volume)\b', p, re.I) and len(p) < 80:
            continue
        out.append(p)
    return out


def slice_mid(paras, start, want):
    """Whole paragraphs from `start` (a fraction of the book) until `want` sentences."""
    i = int(len(paras) * start)
    got, n = [], 0
    while i < len(paras) and n < want:
        got.append(paras[i])
        n += max(1, len(SENT_END.findall(paras[i])))
        i += 1
    return got, n


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('src_dir'); ap.add_argument('out')
    ap.add_argument('--sentences', type=int, default=130)
    ap.add_argument('--start', type=float, default=0.45)
    a = ap.parse_args()

    sections, meta = [], []
    for cls, gid, work, author in CLASSES:
        raw = open(os.path.join(a.src_dir, f'pg{gid}.txt'), encoding='utf-8-sig').read()
        paras, n = slice_mid(paragraphs(body(raw)), a.start, a.sentences)
        meta.append({'class': cls, 'work': work, 'author': author, 'gutenberg': gid,
                     'paragraphs': len(paras), 'approx_sentences': n})
        ps = '\n'.join(f'<p>{html.escape(p, quote=False)}</p>' for p in paras)
        sections.append(f'<section><title><p>{html.escape(cls.capitalize())}</p></title>\n{ps}\n</section>')
        print(f'{cls:10} {work:28} {len(paras):3} paragraphs, ~{n} sentences')

    fb2 = ('<?xml version="1.0" encoding="UTF-8"?>\n'
           '<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0">\n'
           '<description><title-info><genre>prose</genre>'
           '<author><first-name>Various</first-name><last-name>Authors</last-name></author>'
           '<book-title>Hard bench: five registers</book-title><lang>en</lang>'
           '</title-info></description>\n<body>\n' + '\n'.join(sections) + '\n</body></FictionBook>\n')
    open(a.out, 'w', encoding='utf-8').write(fb2)
    json.dump(meta, open(os.path.splitext(a.out)[0] + '.classes.json', 'w'), indent=1)


if __name__ == '__main__':
    main()
