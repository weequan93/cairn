#!/usr/bin/env python3
"""把 docs/*.md 生成为 site/docs/*.html(无第三方依赖),让官网和控制台里的文档链接可以直接打开。
用法:python3 scripts/build_docs.py
"""
import html, os, re, sys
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
    s = re.sub(r'\[([^\]]+)\]\(([^)]+)\)', lambda m: '<a href="%s">%s</a>' % (html.escape(link_fix(m.group(2))), m.group(1)), s)
    return re.sub(r'\0(\d+)\0', lambda m: '<code>%s</code>' % codes[int(m.group(1))], s)

def convert(md):
    lines, out, toc, i = md.split('\n'), [], [], 0
    def para_end(l): return not l.strip() or re.match(r'^(#{1,4} |```|>|\||\s*[-*] |\s*\d+\. |---)', l)
    while i < len(lines):
        l = lines[i]
        if l.startswith('```'):
            lang = l[3:].strip(); buf = []; i += 1
            while i < len(lines) and not lines[i].startswith('```'): buf.append(lines[i]); i += 1
            i += 1
            label = '<div class="code__bar"><span>%s</span></div>' % (('Mermaid 图(源码)' if lang == 'mermaid' else html.escape(lang))) if lang else ''
            out.append('<div class="code">%s<pre>%s</pre></div>' % (label, html.escape('\n'.join(buf)))); continue
        m = re.match(r'^(#{1,4}) (.+)$', l)
        if m:
            n, t = len(m.group(1)), m.group(2); sid = slug(t)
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

TPL = '''<!doctype html>
<html lang="zh-CN" data-theme="light">
<head>
  <meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%(title)s · Cairn 文档</title>
  <meta name="theme-color" content="#faf9f7"><link rel="icon" href="../assets/img/favicon.svg" type="image/svg+xml">
  <link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600;700&family=JetBrains+Mono:wght@400;500;600&display=swap">
  <script>(function(){var t;try{t=localStorage.getItem('cairn-theme')}catch(e){}if(!t)t=matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light';document.documentElement.setAttribute('data-theme',t)})();</script>
  <link rel="stylesheet" href="../assets/css/tokens.css"><link rel="stylesheet" href="../assets/css/styles.css"><link rel="stylesheet" href="../assets/css/docs.css">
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
  <main id="main" class="prose">%(body)s<p class="faint" style="margin-top:3rem;font-size:var(--fs-xs)">本页由 <code>scripts/build_docs.py</code> 从 <code>docs/%(src)s</code> 生成。设计阶段文档,数值均为占位假设。</p></main>
</div>
<script src="../assets/js/main.js"></script>
</body></html>
'''
for f, name, title, md in docs:
    body, toc = convert(md)
    side = ''.join('<a href="%s.html"%s>%s</a>' % (n, ' aria-current="page"' if n == name else '', html.escape(t)) for _, n, t, _ in docs)
    open(os.path.join(OUT, name + '.html'), 'w', encoding='utf-8').write(TPL % dict(title=html.escape(title), side=side, body=body, src=f))
    print('built', name + '.html')
