"""Run with Python-Markdown and beautifulsoup4. Builds into a fresh directory."""
import json
import subprocess
import sys
from pathlib import Path
from urllib.parse import urlsplit

import markdown
from bs4 import BeautifulSoup

out = Path(sys.argv[1])
out.mkdir()
repo = 'https://github.com/eghansah/orchestrator'
home = Path('docs/index.html').read_text()
groups = {
    'Getting started': {'overview':'Overview','install':'Installation','server-setup':'Public server','deploy':'Manual deployment'},
    'Workloads': {'apps':'Deploy an app','templates-secrets-config':'Secrets and config','agents':'Scripts and AI agents'},
    'Operations': {'production':'Production guide','openbao-setup':'OpenBao setup','mesh-acceptance':'Mesh testing'},
    'Project': {'CHANGELOG':'Changelog','roadmap':'Roadmap'},
    'Design & development': {}
}
files = {'overview':Path('README.md')}
for file in sorted(Path('docs').glob('*.md')):
    if not any(file.stem in group for group in groups.values()):
        groups['Design & development'][file.stem] = file.stem.replace('-', ' ').capitalize()
    files[file.stem] = file

nav = '<nav>'+home.split('<nav>')[1].split('</nav>')[0]+'</nav>'
nav = nav.replace('href="#"','href="index.html"').replace('#features','index.html#features').replace(repo+'/tree/main/docs','overview.html')
style = '''
nav{width:94%;max-width:1440px}
main{display:grid;grid-template-columns:240px minmax(0,1fr) 210px;gap:4vw;width:94%;max-width:1440px;margin:0 auto}
aside{position:sticky;top:0;max-height:100vh;overflow:auto;padding:32px 0;scrollbar-width:thin;scrollbar-color:#354149 transparent}
aside a{display:block;font-size:14px;line-height:1.45;padding:7px 10px;color:#adb8c0;border-radius:6px}
aside a:hover,[aria-current]{background:#16332f;color:var(--mint)}
aside small{display:block;margin:24px 10px 10px;text-transform:uppercase}
input{width:100%;background:#11191e;color:white;border:1px solid #354149;border-radius:7px;padding:12px}
.doc{min-width:0;padding:48px 0 100px;line-height:1.7;color:#c3ccd1;overflow-wrap:anywhere}
.doc h1{font-size:44px;letter-spacing:-.045em;margin:16px 0 28px}
.doc h2{font-size:28px;margin-top:44px;border-top:1px solid var(--line);padding-top:26px}
.doc :is(h1,h2,h3,strong){color:white;line-height:1.22}
.doc p{color:inherit;margin:16px 0}
.doc a{color:var(--mint);text-decoration:underline;text-underline-offset:3px}
pre,code{background:#141e24;border-radius:5px;padding:3px 5px;font:14px/1.65 monospace}
pre,table{overflow:auto;display:block}
pre{padding:18px;border:1px solid #2a373f;color:#b2f9df}
pre code{padding:0}
table{border-collapse:collapse;font-size:14px}
td,th{padding:10px;border:1px solid #354149;text-align:left}
blockquote{border-left:3px solid var(--mint);padding-left:18px;margin:0}
.doc footer{display:flex;justify-content:space-between;margin-top:48px}
#menu{display:none}
@media(max-width:1050px){main{grid-template-columns:230px minmax(0,1fr)}aside:last-child{display:none}}
@media(max-width:800px){main{display:block;width:90%}aside:first-child{display:none;position:static;max-height:none}aside.open:first-child{display:block}#menu{display:block;margin-top:20px}.doc{padding-top:24px}.doc h1{font-size:34px}}
'''
script = '''
const search=document.querySelector('input')
const results=document.querySelector('#results')
search.oninput=()=>{
  const query=search.value.trim().toLowerCase()
  document.querySelector('#links').hidden=Boolean(query)
  results.replaceChildren()
  if(!query)return
  for(const [url,title,body] of pages){
    const index=body.toLowerCase().indexOf(query)
    if(index<0 && !title.toLowerCase().includes(query))continue
    const link=document.createElement('a')
    link.href=url
    link.textContent=title+' — '+body.slice(Math.max(0,index-24),index+65)+'…'
    results.append(link)
  }
  if(!results.childElementCount)results.textContent='No matching guides'
}
'''
pages = []
names = {key:title for group in groups.values() for key,title in group.items()}
order = list(names)
for i,key in enumerate(order):
    file = files[key]
    body = BeautifulSoup(markdown.markdown(file.read_text(),extensions=['tables','fenced_code','toc','sane_lists']), 'html.parser')
    for link in body.select('a[href]'):
        url = urlsplit(link['href'])
        if url.scheme or not url.path:
            continue
        target = (file.parent/url.path).resolve()
        if target in (p.resolve() for p in files.values()):
            slug = 'overview' if target.name=='README.md' else target.stem
            link['href'] = slug+'.html'+('#'+url.fragment if url.fragment else '')
        else:
            link['href'] = repo+'/blob/main/'+str(target.relative_to(Path.cwd()))
    pages.append((key+'.html',names[key],' '.join(body.stripped_strings)))
    links = ''
    for heading,group in groups.items():
        links += f'<small>{heading}</small>'
        for slug,title in group.items():
            active = 'aria-current="page"' if key==slug else ''
            links += f'<a {active} href="{slug}.html">{title}</a>'
    toc = ''.join(f'<a href="#{h["id"]}">{h.get_text()}</a>' for h in body.select('h2[id]'))
    prev = f'<a href="{order[i-1]}.html">← {names[order[i-1]]}</a>' if i else '<b></b>'
    nxt = f'<a href="{order[i+1]}.html">{names[order[i+1]]} →</a>' if i+1<len(order) else ''
    page = home.split('<nav>')[0].replace('Orchestrator · Rootless container runtime',names[key]+' · Orchestrator')
    page += f'''<style>{style}</style>{nav}<main>
<button id="menu" onclick="document.querySelector('aside').classList.toggle('open')">☰ Browse & search docs</button>
<aside><input type="search" placeholder="Search documentation" aria-label="Search documentation">
<div id="results" aria-live="polite"></div><div id="links">{links}</div></aside>
<div class="doc"><small>{next(name for name,group in groups.items() if key in group).upper()}</small>
{body}<footer>{prev}{nxt}</footer></div>
<aside><small>ON THIS PAGE</small>{toc}</aside></main>
<script src="search.js"></script></html>'''
    (out/(key+'.html')).write_text(page)
(out/'search.js').write_text('const pages='+json.dumps(pages)+'\n'+script)
(out/'index.html').write_text(home)
