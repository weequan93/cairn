import { $, $$, api, esc, ico, num, stamp, pageHead, empty, table, busy, pages, listAll, toast, options, info, dialog, confirmAction,
  codeBlock, onForm, alertBox, task, showError, session } from './ui.js';

import {failureRate,failureSamples} from './failure-samples.js';
import {reparse} from './reparse.js';

const formats=[['auto','自动识别'],['json','JSON'],['logfmt','logfmt'],['nginx','nginx'],['syslog','Syslog'],['log4j','Log4j'],['grok','Grok'],['regex','正则'],['jsonpath','JSON Path']];
const formatName=type=>formats.find(item=>item[0]===type)?.[1]||'未知格式';
const rate=item=>item.tested?(100*item.passed/item.tested).toFixed(1)+'%':'未回测';
const meter=item=>`<div class="flow compact"><div class="meter meter--${item.can_activate?'ok':'warn'}"><progress value="${item.passed}" max="${item.tested||1}" aria-label="回测成功率"></progress></div>
  <small>${rate(item)} · ${num(item.passed)} / ${num(item.tested)}</small></div>`;

function suggest(line){
  const words=line.trim().split(/\s+/);
  const known=new Set();
  const out=[];
  for(const [i,word] of words.entries()){
    let name='',body='\\S+';
    if(/^\d{1,3}(?:\.\d{1,3}){3}$/.test(word))name='ip';
    else if(/^\d{4}-\d\d-\d\d[T\d:.+-]*Z?$/.test(word))name='timestamp';
    else if(/^\d\d:\d\d:/.test(word))name='time';
    else if(/^(TRACE|DEBUG|INFO|WARN|ERROR|FATAL)$/i.test(word))name='level';
    else if(/^\d+$/.test(word)){name=word.length===3?'status':'number';body='\\d+';}
    else if(word.startsWith('/'))name='path';
    else if(/^(GET|HEAD|POST|PUT|PATCH|DELETE|OPTIONS)$/.test(word))name='method';
    else if(i===0&&words.length>1)name='service';
    if(!name||i>=14){out.push('(?P<body>.+)');break;}
    if(known.has(name))name+=i;
    known.add(name);
    out.push('(?P<'+name+'>'+body+')');
  }
  return '^\\s*'+out.join('\\s+')+'\\s*$';
}
const example=[
  'time=2026-12-22T17:07:48+08:00 level=error order=1234 duration_ms=5012 msg="charge timeout"',
  'time=2026-12-22T17:07:49+08:00 level=info order=1235 duration_ms=87 msg="charge ok"'
].join('\n');
const guide=open=>`<details class="panel rule-guide" ${open?'open':''}><summary>这个页面做什么？</summary>
  <div class="rule-guide__body">
    <p>把一整行文本日志拆成可以单独搜索和筛选的字段。</p>
    <div class="rule-guide__demo">
      <div><span class="rule-guide__label">拆分前：一行文本</span><code>level=error order=1234 duration_ms=5012</code></div>
      <span aria-hidden="true">→</span>
      <div><span class="rule-guide__label">拆分后：字段</span><span class="actions-row"><span class="badge">level = error</span><span class="badge">order = 1234</span><span class="badge">duration_ms = 5012</span></span></div>
    </div>
    <p class="muted">应用已经发送 JSON 日志时，通常不需要规则。规则启用后只影响新写入的日志；解析失败时保留原文并标记 parse_error。</p>
  </div></details>`;
function getLines(){
  const lines=$('#samples').value.split(/\r?\n/).filter(s=>s.trim());
  if(lines.length>20)throw new Error('样本最多 20 行，请减少行数。');
  return lines;
}
function rule(kind){
  const value=$('#mapping').value.trim();
  let mapping={};
  if(value){
    try{mapping=JSON.parse(value);}catch{throw new Error('字段映射需要合法的 JSON 对象，请检查引号和逗号。');}
    if(!mapping||Array.isArray(mapping)||typeof mapping!=='object'||Object.values(mapping).some(v=>typeof v!=='string'))throw new Error('请用字符串指定每个目标字段的来源路径。');
  }
  return {kind,spec:['grok','regex'].includes(kind)?$('#pattern').value:'',mapping,timezone:$('#timezone').value.trim()};
}

async function backtest(item,reload) {
  const d=dialog({title:`回测 · ${item.name}`,desc:'从绑定范围内读取最近的真实日志，最多 200 条。成功率需达到 95% 才能启用。',body:busy()});
  const content=$('.dialog-content',d);
  try{
    const r=await api('parsers/'+item.id+'/backtest','POST',{});
    reload();
    if(!d.open)return;
    content.innerHTML=`<h4>版本 v${r.version} · ${r.can_activate?'回测通过':'未达启用要求'}</h4>${meter(r)}
    ${r.failures?.length?table(['失败样本','原因'],r.failures.map(f=>`<tr><td><span class="sample-fail">${esc(f.raw)}</span></td><td>${esc(f.error)}</td></tr>`).join('')):''}
    ${alertBox}<div class="modal__foot"><button data-close class="btn btn--secondary">关闭</button>
    ${r.can_activate&&item.active_version!==r.version?'<button id="enable" class="btn btn--primary">启用规则</button>':''}</div>`;
    const enable=$('#enable',d);
    if(enable)enable.onclick=event=>task(event.currentTarget,$('[role=alert]',d),async()=>{
      await api('parsers/'+item.id+'/activate','POST',{version:r.version});d.finish();toast('已启用规则');reload();
    });
  }catch(err){content.innerHTML=alertBox;showError($('[role=alert]',d),err);}
}

async function versions(item,reload){
  const {parser,versions}=await api('parsers/'+item.id);
  const d=dialog({title:'版本历史',desc:parser.name+' · 只能回退到通过回测的旧版本。保留最近 50 个版本和使用中的版本。',wide:true,
    foot:'<button data-reparse class="btn btn--secondary">重新解析历史日志</button>',body:versions.map(v=>`
    <section class="flow compact"><div class="list-line"><strong>v${v.version} · ${formatName(v.rule.kind)} ${v.version===parser.active_version?' · 使用中':''}</strong>
    ${v.can_activate&&v.version<parser.active_version?`<button data-version="${v.version}" class="btn btn--secondary btn--sm">回退到此版本</button>`:''}</div>
    <small class="muted">${stamp(v.created_at)} · ${rate(v)}</small>
    <details><summary>查看规则</summary>${codeBlock('JSON',JSON.stringify(v.rule,null,2),false)}</details></section>`).join('')+alertBox});
  $('[data-reparse]',d).onclick=()=>{d.finish();reparse(parser,versions);};
  $$('[data-version]',d).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',d),async()=>{
    if(await confirmAction('回退解析规则？',`后续写入将使用 v${b.dataset.version} 解析，历史日志保持原样。`,'回退规则',false)){
      await api('parsers/'+item.id+'/rollback','POST',{version:Number(b.dataset.version)});
      d.finish();toast('已回退版本');reload();
    }
  }));
}

export async function mount(root){
  const [{services},sources]=await Promise.all([api('services'),listAll('sources')]);
  root.innerHTML=pageHead('解析规则','把文本日志拆成字段，方便搜索和筛选。',
    '<a class="btn btn--secondary" href="logs.html?range=24h&parse_error=true">查看失败日志</a>')+
  `<div id="guide"></div>
   <section class="panel">
    <div class="panel__head"><div><h2>已有规则</h2><p>数据源专属规则优先于同一服务的通用规则。</p></div><button class="btn btn--secondary btn--sm" id="new">新建规则</button></div>
    <div id="rules">${busy()}</div></section>
   <section class="panel" id="editor"><div class="panel__head"><div><h2 id="editor-title">新建规则</h2><p>按三步完成：粘贴样本、检查结果、命名保存。</p></div>
   <div class="actions-row"><label for="kind" class="muted">日志格式</label><select class="select" id="kind">${options(formats)}</select></div></div>
   <form class="panel__body" autocomplete="off" id="rule-form">
    <div class="parser-grid">
      <div class="flow">
       <div class="list-line"><h3 class="step"><span>1</span>粘贴样本</h3><button type="button" class="btn btn--link" id="example">填入示例</button></div>
       <label class="field">样本日志（1 到 20 行）<textarea class="textarea sample-input" id="samples" spellcheck="false" placeholder="粘贴日志，每行一条。"></textarea><span class="field__hint" id="detected" aria-live="polite"></span></label>
       <label class="field" id="custom-pattern" hidden><span>匹配表达式</span><textarea class="textarea mono" id="pattern" spellcheck="false"></textarea><small id="syntax" class="muted"></small></label>
       <div><button type="button" class="btn btn--secondary btn--sm" id="suggest">${ico('sparkle')}根据样本生成正则</button>
       ${session.local_model?`<button type="button" class="btn btn--secondary btn--sm" id="model-rule">请本地模型生成</button>`:''}
       <p class="field__hint">按首行结构推断。${session.local_model?'选择模型时，前 5 行会经脱敏后交给本机模型。':''}请在预览中检查提取的字段。</p></div>
       <details id="map-config"><summary>字段映射和时区</summary><div class="flow">
        <label class="field">字段映射（JSON）<textarea class="textarea mono" id="mapping" spellcheck="false" placeholder='{"level": "$.severity", "trace_id": "$.request.trace"}'></textarea>
         <small class="field__hint">键为目标字段，值为来源字段或 JSON 路径。</small></label>
        <label class="field">没有时区时使用<input class="input" id="timezone" placeholder="跟随数据源（默认 UTC）"><small class="field__hint">留空使用数据源时区，指定时区会覆盖该设置。</small></label>
       </div></details>
      </div>
      <div class="flow compact"><h3 class="step"><span>2</span><span id="summary" aria-live="polite">预览结果</span></h3><div class="panel preview-table" id="preview"></div></div>
    </div>
    <h3 class="step"><span>3</span>命名并保存</h3>
    <div class="form-strip">
      <label class="field">规则名称<input class="input" required id="rule-name" maxlength="100" placeholder="支付服务日志"></label>
      <label class="field">绑定到<select class="select" id="binding">${options([['','指定服务名'],...sources.map(s=>[s.id,'数据源 · '+s.name])])}</select></label>
      <label class="field" id="service-label">服务名<input class="input" id="bind-service" list="services" maxlength="128" required placeholder="payments"></label>
      <datalist id="services">${options(services)}</datalist>
    </div>
    ${alertBox}<div class="actions-row end"><small class="muted">成功率达到 95% 后可启用</small><button type="submit" class="btn btn--secondary" value="save">保存草稿</button>
    <button type="submit" class="btn btn--primary" value="test">保存并回测</button></div>
   </form></section>`;
  let editing=null,timeout,pending;
  const sample=$('#samples'),kind=$('#kind'),preview=$('#preview');
  const binding=$('#binding'),service=$('#bind-service'),form=$('#rule-form');
  const currentFormat=async (lines,signal)=>{
    if(kind.value!=='auto')return kind.value;
    if(!lines.length)throw new Error('请粘贴日志样本或指定解析格式。');
    const guess=await api('parsers/detect','POST',{lines},signal);
    if(guess.kind==='unknown')throw new Error('未能识别格式，请选择自定义正则或 Grok。');
    $('#detected').textContent=`已识别为 ${formatName(guess.kind)} · 匹配率 ${Math.round(100*guess.confidence)}%`;
    return guess.kind;
  };
  function schedule(){
    pending?.abort();clearTimeout(timeout);
    $('#detected').textContent='';$('#summary').textContent='预览结果';
    const custom=['regex','grok'].includes(kind.value);
    $('#custom-pattern').hidden=!custom;
    $('#pattern').required=custom;
    $('#syntax').textContent=kind.value==='regex'?'使用命名分组，例如 (?P<level>\\w+) (?P<body>.+)':'示例 %{LOGLEVEL:level} %{GREEDYDATA:body}';
    if(kind.value==='jsonpath')$('#map-config').open=true;
    if(!sample.value.trim()){preview.innerHTML=empty('等待样本','粘贴一条或多条原始日志，查看各行提取的字段。','','filter');return;}
    preview.innerHTML=busy();
    pending=new AbortController();
    const {signal}=pending;
    timeout=setTimeout(async()=>{
      try {
        const lines=getLines();
        const format=await currentFormat(lines,signal);
        const result=await api('parsers/preview','POST',{lines,rule:rule(format)},signal);
        if(signal.aborted)return;
        $('#summary').textContent=`预览 · 成功 ${result.passed} / ${result.total} 行`;
        preview.innerHTML=table(['行','字段与原文'],result.items.map((r,i)=>`<tr class="${r.ok?'':'is-fail'}"><td>${i+1}</td><td>
          <div class="result-fields">${esc(r.ok?JSON.stringify(r.fields,null,2):r.error)}</div>
          <span class="raw" title="${esc(r.raw)}">${esc(r.raw)}</span></td></tr>`).join(''));
      }catch(err){if(!signal.aborted)preview.innerHTML=info(esc(err.message),true);}
    },250);
  }
  function updateBinding(){
    $('#service-label').hidden=Boolean(binding.value);
    service.required=!binding.value;
  }
  function edit(item){
    editing=item;
    form.reset();
    $('[role=alert]',form).hidden=true;
    $('#editor-title').textContent=item?'编辑规则 · 发布为 v'+(item.version+1):'新建规则';
    $('#rule-name').value=item?.name||'';
    kind.value=item?.rule.kind||'auto';
    $('#pattern').value=item?.rule.spec||'';
    $('#mapping').value=item?.rule.mapping?JSON.stringify(item.rule.mapping,null,2):'';
    $('#map-config').open=Boolean(item?.rule.mapping||item?.rule.timezone&&item?.rule.timezone!=='UTC');
    $('#timezone').value=item?.rule.timezone||'';
    binding.value=item?.source_id||'';
    service.value=item?.service||'';
    binding.disabled=service.disabled=!!item;
    updateBinding();schedule();sample.focus();
  }
  $('#new').onclick=()=>edit(null);
  $('#example').onclick=()=>{
    if(sample.value.trim()&&sample.value!==example){sample.focus();$('#detected').textContent='请先清空样本框，再填入示例。';return;}
    sample.value=example;kind.value='auto';schedule();sample.focus();
  };
  binding.onchange=updateBinding;
  for(const input of [kind,sample,$('#pattern'),$('#mapping'),$('#timezone')])input.oninput=schedule;
  if(session.local_model)$('#model-rule').onclick=e=>task(e.currentTarget,$('[role=alert]',form),async()=>{
    const text=sample.value;
    if(!text.trim())throw new Error('请先粘贴样本。');
    const previous=$('#pattern').value;
    const {pattern}=await api('assist/parser','POST',{lines:getLines().slice(0,5)});
    if(sample.value!==text||$('#pattern').value!==previous)throw new Error('样本或表达式有改动，请重新生成。');
    kind.value='regex';$('#pattern').value=pattern;schedule();$('#pattern').focus();
  });
  $('#suggest').onclick=()=>{
    if(!sample.value.trim()){sample.focus();$('#detected').textContent='请先粘贴样本。';return;}
    kind.value='regex';$('#pattern').value=suggest(sample.value.trim().split('\n')[0]);schedule();$('#pattern').focus();
  };
  const reload=pages($('#rules'),async cursor=>{
    const {items,next_cursor}=await api('parsers?cursor='+encodeURIComponent(cursor));
    // Explain the page while there is nothing on it yet; afterwards keep it folded.
    if(!$('#guide').firstChild)$('#guide').innerHTML=guide(!items.length);
    return {next_cursor,html:!items.length?'<p class="panel__body muted">暂无解析规则。在下方保存第一条，回测通过后即可启用。</p>':
      table(['名称 / 格式','绑定','生效版本','24h 失败','最新回测','操作'],items.map((p,i)=>`<tr data-row="${i}">
       <td><span class="cell-main">${esc(p.name)}</span><span class="cell-sub">v${p.version} · ${formatName(p.rule.kind)}</span></td>
       <td>${esc(p.source_id?(sources.find(s=>s.id===p.source_id)?.name||'数据源已删除'):p.service)}</td>
       <td><div class="rule-switch"><button class="switch" role="switch" type="button" aria-label="启用 ${esc(p.name)}" aria-checked="${!!p.active_version}" data-toggle="${p.active_version?'deactivate':'activate'}" ${!p.active_version&&!p.can_activate?'disabled title="回测通过后才可启用"':''}><i></i></button>
       <span class="badge ${p.active_version?'badge--success':''}">${p.active_version?'v'+p.active_version:'未启用'}</span></div></td>
       <td>${failureRate(p)}</td><td>${p.tested?meter(p):'待回测'}</td>
       <td class="actions"><button class="btn btn--link" data-edit>编辑</button><button class="btn btn--link" data-test>回测</button>
       ${p.can_activate&&p.active_version&&p.version!==p.active_version?`<button class="btn btn--link" data-toggle="activate">启用 v${p.version}</button>`:''}
       <button class="btn btn--link" data-history>版本</button><button class="btn btn--link is-danger" data-delete>删除</button></td></tr>`).join('')),
      bind:container=>$$('[data-row]',container).forEach(row=>{
        const item=items[Number(row.dataset.row)];
        const failures=$('[data-failures]',row);
        if(failures)failures.onclick=()=>failureSamples('parsers',item);
        $('[data-edit]',row).onclick=()=>edit(item);
        $('[data-test]',row).onclick=()=>backtest(item,reload);
        $('[data-history]',row).onclick=e=>task(e.currentTarget,null,()=>versions(item,reload));
        $$('[data-toggle]',row).forEach(b=>b.onclick=()=>task(b,null,async()=>{
          const enable=b.dataset.toggle==='activate';
          if(!enable&&!await confirmAction('停用解析规则？','之后的日志将停止使用这条规则，现有日志保持原样。','停用规则'))return;
          await api('parsers/'+item.id+'/'+b.dataset.toggle,'POST',{version:item.version});
          toast(enable?'规则已启用':'规则已停用');await reload();
        }));
        $('[data-delete]',row).onclick=e=>task(e.currentTarget,null,async()=>{
          if(await confirmAction('删除规则？',`「${item.name}」的全部版本都会删除，已有日志会保留。`,'删除规则')){
            await api('parsers/'+item.id,'DELETE',{confirm:true});if(editing?.id===item.id)edit(null);
            toast('规则已删除');await reload(true);
          }
        });
      })};
  });
  let saving=false;
  onForm(form,async(_,button)=>{
    if(saving)return;
    saving=true;
    try{
      const format=await currentFormat(getLines());
      const draft={name:$('#rule-name').value,rule:rule(format)};
      if(binding.value)draft.source_id=binding.value;else draft.service=service.value.trim();
      const item=await api(editing?'parsers/'+editing.id:'parsers',editing?'PUT':'POST',draft);
      edit(null);toast('已保存为 v'+item.version);await reload(true);
      if(button?.value==='test')await backtest(item,reload);
    }finally{saving=false;}
  });
  schedule();await reload();
}
