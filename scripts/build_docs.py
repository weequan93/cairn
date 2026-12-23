#!/usr/bin/env python3
"""把 docs/*.md 生成为 site/docs/*.html(无第三方依赖),让官网和控制台里的文档链接可以直接打开。
用法:python3 scripts/build_docs.py
"""
import html, os, re
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC, OUT = os.path.join(ROOT, 'docs'), os.path.join(ROOT, 'site', 'docs')
os.makedirs(OUT, exist_ok=True)

def slug(t): return re.sub(r'[^\w一-鿿]+', '-', t).strip('-').lower()
def link_fix(u):
    m = re.match(r'^(?:\./)?([\w\-]+)\.md(#.*)?$', u)
    if m: return ('index' if m.group(1).lower() == 'readme' else m.group(1)) + '.html' + (m.group(2) or '')
    return u
def inline(s):
    s = html.escape(s, quote=False)
    s = s.replace('&lt;br&gt;', '<br>')
    codes = []
    def keep(m): codes.append(m.group(1)); return '\0%d\0' % (len(codes) - 1)
    s = re.sub(r'`([^`]+)`', keep, s)
    s = re.sub(r'\*\*([^*]+)\*\*', r'<strong>\1</strong>', s)
    s = re.sub(r'(?<![\w*])\*([^*\s][^*]*)\*(?![\w*])', r'<em>\1</em>', s)
    s = re.sub(r'\[([^\]]+)\]\(([^)]+)\)', lambda m: '<a href="%s">%s</a>' % (html.escape(link_fix(html.unescape(m.group(2)))), m.group(1)), s)
    return re.sub(r'\0(\d+)\0', lambda m: '<code>%s</code>' % codes[int(m.group(1))], s)

def flowchart(lines):
    """Render the top-down Mermaid subset used by the architecture and roadmap."""
    if not lines or lines[0].strip() != 'flowchart TD':
        raise ValueError('expected flowchart TD')
    labels, edges, highlight = {}, [], set()
    def node(spec):
        match = re.fullmatch(r'(\w+)(?:\["([^"]+)"\])?', spec)
        if not match:
            raise ValueError(spec)
        key, label = match.groups()
        if label:
            labels[key] = label.split('<br/>')
        return key
    for line in lines[1:]:
        if line.strip().startswith('style '):
            highlight.add(line.split()[1])
            continue
        match = re.fullmatch(r'(.+?) -->\s*(?:\|"([^"]+)"\| )?(.+)', line.strip())
        if not match:
            raise ValueError(line)
        left, text, right = match.groups()
        edges.append((node(left), node(right), text))
    # Nodes in each rank share their vertical bounds. A long edge enters
    # through the outside gutter so it cannot cross an intermediate node.
    ranks = {key: 0 for key in labels}
    for _ in labels:
        for a, b, _ in edges:
            ranks[b] = max(ranks[b], ranks[a] + 1)
    if max(ranks.values()) >= len(labels):
        raise ValueError('cycle in top-down flowchart')
    paired = len(set(ranks.values())) < len(labels)
    width = 780 if paired else 490
    y, boxes, shapes = 12, {}, []
    for rank in range(max(ranks.values()) + 1):
        keys = [key for key in labels if ranks[key] == rank]
        height = max(len(labels[k]) for k in keys) * 23 + 24
        step = width / len(keys)
        w = min(460, step - 42)
        for index, key in enumerate(keys):
            x = step * (index + .5)
            boxes[key] = (x, y, height)
            stroke = 'var(--accent)' if key in highlight else 'var(--border-strong)'
            fill = 'var(--accent-soft)' if key in highlight else 'var(--surface-2)'
            shapes.append(f'<rect x="{x-w/2}" y="{y}" width="{w}" height="{height}" rx="12" fill="{fill}" stroke="{stroke}" stroke-width="2"/>')
            for n, line in enumerate(labels[key]):
                baseline = y + height/2 + 5 + (n-(len(labels[key])-1)/2)*23
                weight = 650 if n == 0 else 400
                shapes.append(f'<text x="{x}" y="{baseline}" font-weight="{weight}">{html.escape(line)}</text>')
        y += height + 64
    for a, b, text in edges:
        x, top, h = boxes[a]
        u, bottom, _ = boxes[b]
        start = top + h
        if ranks[b] > ranks[a] + 1:
            path = f'M{x} {start} v24 H8 V{bottom-28} H{u}'
        else:
            path = f'M{x} {start} v24 H{u}'
        shapes.append(f'<path d="{path} V{bottom-4} m-5 -7 l5 7 5 -7" fill="none" stroke="var(--accent)" stroke-width="2"/>')
        if text:
            caption = f'<text x="{(x+u)/2}" y="{start+30}" stroke="var(--surface)" stroke-width="7" paint-order="stroke">{html.escape(text)}</text>'
            shapes.append(caption)
    description = '；'.join(labels[a][0] + ' → ' + (t or '') + ' ' + labels[b][0] for a,b,t in edges)
    return (f'<div class="flow-scroll" tabindex="0" role="group" aria-label="流程图"><svg role="img" '
            f'viewBox="0 0 {width} {y-52}" width="{width}" fill="var(--text)" font-size="14" text-anchor="middle">'
            f'<title>{html.escape(description)}</title>{"".join(shapes)}</svg></div>')

def convert(md):
    lines, out, toc, i = md.split('\n'), [], [], 0
    # Several design documents start a second chapter with a top-level heading.
    # Keep a single page title and preserve the hierarchy within each chapter.
    title_seen, shift = False, 0
    def para_end(l): return not l.strip() or re.match(r'^(#{1,4} |```|>|\||\s*[-*] |\s*\d+\. |---)', l)
    while i < len(lines):
        l = lines[i]
        if l.startswith('```'):
            lang = l[3:].strip(); buf = []; i += 1
            while i < len(lines) and not lines[i].startswith('```'): buf.append(lines[i]); i += 1
            i += 1
            if lang == 'mermaid':
                out.append(flowchart(buf))
                continue
            label = '<div class="code__bar"><span>%s</span></div>' % html.escape(lang) if lang else ''
            out.append('<div class="code">%s<pre tabindex="0" role="group" aria-label="%s">%s</pre></div>' %
                       (label, html.escape(lang + ' 代码' if lang else '代码'), html.escape('\n'.join(buf)))); continue
        m = re.match(r'^(#{1,4}) (.+)$', l)
        if m:
            n, t = len(m.group(1)), m.group(2); sid = slug(t)
            if n == 1:
                shift = int(title_seen)
                title_seen = True
            n += shift
            if n in (2, 3): toc.append((n, t, sid))
            out.append('<h%d id="%s">%s</h%d>' % (n, sid, inline(t), n)); i += 1; continue
        if l.strip() == '---': out.append('<hr>'); i += 1; continue
        if l.startswith('>'):
            buf = []
            while i < len(lines) and lines[i].startswith('>'): buf.append(lines[i].lstrip('> ').rstrip()); i += 1
            out.append('<blockquote>%s</blockquote>' % inline(' '.join(buf))); continue
        if l.startswith('|') and i + 1 < len(lines) and re.match(r'^\|[\s:|-]+\|$', lines[i + 1].strip()):
            def cells(r): return [c.strip() for c in r.strip().strip('|').split('|')]
            head = cells(l); i += 2; rows = []
            while i < len(lines) and lines[i].startswith('|'): rows.append(cells(lines[i])); i += 1
            out.append('<div class="table-wrap"><table class="table"><thead><tr>%s</tr></thead><tbody>%s</tbody></table></div>' % (
                ''.join('<th>%s</th>' % inline(c) for c in head), ''.join('<tr>%s</tr>' % ''.join('<td>%s</td>' % inline(c) for c in r) for r in rows))); continue
        m = re.match(r'^(\s*)([-*]|\d+\.) (.*)$', l)
        if m:
            ordered = m.group(2)[0].isdigit(); tag = 'ol' if ordered else 'ul'; items = []
            while i < len(lines):
                mm = re.match(r'^(\s*)([-*]|\d+\.) (.*)$', lines[i])
                if mm: items.append([len(mm.group(1)), mm.group(3)]); i += 1
                elif lines[i].startswith('  ') and lines[i].strip() and items: items[-1][1] += ' ' + lines[i].strip(); i += 1
                else: break
            out.append('<%s>%s</%s>' % (tag, ''.join('<li%s>%s</li>' % (' class="sub"' if d >= 2 else '', inline(t)) for d, t in items), tag)); continue
        if not l.strip(): i += 1; continue
        buf = [l]; i += 1
        while i < len(lines) and not para_end(lines[i]): buf.append(lines[i]); i += 1
        out.append('<p>%s</p>' % inline(' '.join(x.strip() for x in buf)))
    return '\n'.join(out), toc

FILES = sorted(f for f in os.listdir(SRC) if f.endswith('.md'))
def title_of(md, fallback):
    m = re.search(r'^# (.+)$', md, re.M); return m.group(1) if m else fallback
docs = []
for f in FILES:
    md = open(os.path.join(SRC, f), encoding='utf-8').read()
    docs.append((f, 'index' if f.lower() == 'readme.md' else f[:-3], title_of(md, f), md))
docs.sort(key=lambda d: (d[1] != 'index', d[0]))

HEAD = '''<!doctype html>
<html lang="zh-CN" data-theme="light">
<head>
  <meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%(title)s · Cairn 文档</title>
  <meta name="theme-color" content="#faf9f7"><link rel="icon" href="../assets/img/favicon.svg" type="image/svg+xml">
'''
TPL = HEAD + '''  <link rel="stylesheet" href="../assets/css/fonts.css">
  <script>(function(){var t;try{t=localStorage.getItem('cairn-theme')}catch(e){}if(!t)t=matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light';document.documentElement.setAttribute('data-theme',t)})();</script>
  <link rel="stylesheet" href="../assets/css/tokens.css"><link rel="stylesheet" href="../assets/css/styles.css"><link rel="stylesheet" href="../assets/css/docs.css">
<style>.prose { grid-template-columns: minmax(0, 1fr); overflow-wrap: anywhere; }
.flow-scroll { max-width: 100%%; overflow-x: auto; background: var(--surface); border-radius: var(--radius-md); }
.flow-scroll svg { display: block; max-width: none; margin-inline: auto; }
</style>
</head>
<body>
<a class="skip-link" href="#main">跳到主要内容</a>
<header class="nav"><div class="container nav__inner">
  <a class="brand" href="../index.html"><svg class="brand__mark" viewBox="0 0 32 32" aria-hidden="true"><rect x="3" y="20" width="26" height="9" rx="4.5" fill="currentColor" opacity=".9"/><rect x="7" y="11.5" width="18" height="7" rx="3.5" fill="currentColor" opacity=".6"/><rect x="11.5" y="4" width="9" height="6" rx="3" fill="var(--accent)"/></svg>Cairn<span class="brand__cn">文档</span></a>
  <nav class="nav__links" aria-label="主导航"><a class="nav__link" href="../index.html">官网</a><a class="nav__link" href="../product.html">产品</a><a class="nav__link" href="../app/index.html">控制台演示</a><a class="nav__link" href="index.html" aria-current="page">文档</a></nav>
  <div class="nav__actions"><button class="icon-btn theme-toggle" type="button" data-theme-toggle aria-label="切换主题"><svg class="i icon-sun"><use href="#i-sun"/></svg><svg class="i icon-moon"><use href="#i-moon"/></svg></button><button class="icon-btn nav__toggle" type="button" data-nav-toggle aria-label="打开菜单" aria-expanded="false" aria-controls="nav-menu"></button></div>
</div></header>
<div class="nav__menu" id="nav-menu"><a class="nav__link" href="../index.html">官网</a><a class="nav__link" href="../product.html">产品</a><a class="nav__link" href="../app/index.html">控制台演示</a><a class="nav__link" href="index.html">文档</a></div>
<div class="container docs-layout">
  <aside aria-label="文档目录"><nav class="toc"><div class="toc__title">文档</div>%(side)s</nav></aside>
  <main id="main" class="prose">%(body)s<p class="faint" style="margin-top:3rem;font-size:var(--fs-xs)">本页由 <code>scripts/build_docs.py</code> 从 <code>docs/%(src)s</code> 生成。%(note)s</p></main>
</div>
<script src="../assets/js/main.js"></script>
</body></html>
'''
# Keep the same markup and navigation style for the public documentation
# and the embedded offline manual. The live console only links to local assets
# and omits the static demo. No unauthenticated state is embedded.
GUIDE = os.path.join(ROOT, 'console', 'guide')
os.makedirs(GUIDE, exist_ok=True)
# Customers can read everything in the embedded manual, so it is an allow list:
# design, operations and review documents stay out unless named here.
CUSTOMER = {'10-collectors', '12-api'}
manual = [doc for doc in docs if doc[1] in CUSTOMER or doc[1].startswith('connect-')]


def without_internal_links(body):
    """Keep the words of a link that points at a document customers do not get."""
    names = {doc[1] for doc in manual}
    return re.sub(r'<a href="([\w\-]+)\.html(?:#[^"]*)?">(.*?)</a>',
                  lambda m: m.group(0) if m.group(1) in names else m.group(2), body)


def navigation(items, current):
    # The collector handbook indexes the per-source guides. Keep the other
    # sidebars concise and insert the current scenario beside that handbook.
    visible = [doc for doc in items if not doc[1].startswith('connect-')]
    if current.startswith('connect-'):
        active = next(doc for doc in items if doc[1] == current)
        pos = next(i for i, doc in enumerate(visible) if doc[1] == '10-collectors')
        visible.insert(pos + 1, active)
    return ''.join('<a href="%s.html"%s>%s</a>' %
                   (n, ' aria-current="page"' if n == current else '', html.escape(t))
                   for _, n, t, _ in visible)

OFFLINE = HEAD + '''  <script src="../theme.js"></script>
  <link rel="stylesheet" href="../css/fonts.css">
  <link rel="stylesheet" href="../tokens.css"><link rel="stylesheet" href="../styles.css">
  <link rel="stylesheet" href="../docs.css"><link rel="stylesheet" href="../live.css">
</head>
<body class="guide-body">
<a class="skip-link" href="#main">跳到主要内容</a>
<header class="nav"><div class="container nav__inner">
  <a class="brand" href="/console/"><svg class="brand__mark" viewBox="0 0 32 32" aria-hidden="true"><rect x="3" y="20" width="26" height="9" rx="4.5" fill="currentColor" opacity=".9"/><rect x="7" y="11.5" width="18" height="7" rx="3.5" fill="currentColor" opacity=".6"/><rect x="11.5" y="4" width="9" height="6" rx="3" fill="var(--accent)"/></svg>Cairn<span class="brand__cn">使用指南</span></a>
  <div class="nav__actions"><button class="icon-btn theme-toggle" type="button" data-theme-toggle aria-label="切换主题"><svg class="i icon-sun"><use href="#i-sun"/></svg><svg class="i icon-moon"><use href="#i-moon"/></svg></button><a class="btn btn--secondary btn--sm" href="/console/">返回控制台</a></div>
</div></header>
<div class="container docs-layout">
  <aside aria-label="使用指南"><nav class="toc"><div class="toc__title">使用指南</div>%(side)s</nav></aside>
  <main id="main" class="prose">%(body)s</main>
</div>
<script src="../main.js"></script>
<script type="module" src="../guide.js"></script>
</body></html>
'''
OFFLINE = OFFLINE.replace('../assets/img/favicon.svg', '../favicon.svg')

for f, name, title, md in docs:
    body, toc = convert(md)
    current = name.startswith('connect-') or (name[:2].isdigit() and int(name[:2]) >= 9)
    note = '' if name == 'index' or current else '原始方案中的目标和假设请对照<a href="09-operations.html">运行指南</a>与<a href="11-evaluation.html">验收记录</a>。'
    side = navigation(docs, name)
    open(os.path.join(OUT, name + '.html'), 'w', encoding='utf-8').write(TPL % dict(title=html.escape(title), side=side, body=body, src=f, note=note))
    if name in [d[1] for d in manual]:
        links = navigation(manual, name)
        with open(os.path.join(GUIDE, name + '.html'), 'w', encoding='utf-8') as output:
            output.write(OFFLINE % dict(title=html.escape(title), side=links, body=without_internal_links(body)))
    print('built', name + '.html')
