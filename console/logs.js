import { $, $$, api, can, esc, ico, num, stamp, bytes, pageHead, empty, busy, dialog, options, localTime, pager, showError,
  alertBox, codeBlock, bindCopy, copyText, saveFile, onForm, toast, task, session } from './ui.js';
import { levels, logButton, details } from './log-detail.js';
import { ranges, natural, savedViews, searchAddress, readAddress } from './views.js';

function histogram(target,bars,zoom){
  if(!bars?.length)return;
  const peak=Math.max(1,...bars.map(b=>b.count));
  const label=b=>`${stamp(b.from).slice(5)} – ${stamp(b.to).slice(5)} · ${num(b.count)} 条 · ${num(b.errors)} 个错误`;
  target.innerHTML=`<div class="hist" role="group" aria-label="写入量直方图，点击或拖动选择时间范围">
   ${bars.map((b,i)=>`<button type="button" data-bin="${i}" aria-label="${label(b)}" tabindex="${i===0?0:-1}"><i class="${b.errors?'has-err':''}"></i></button>`).join('')}</div>
   <div class="axis-labels"><span>${stamp(bars[0].from).slice(5)}</span><span id="bar-label">点击或拖选以缩小范围，红色为错误</span><span>${stamp(bars.at(-1).to).slice(5)}</span></div>`;
  const chart=$('.hist',target), hint=$('#bar-label',target);
  const buttons=$$('button',chart);
  let start=-1;
  const bin=e=>{
    const first=buttons[0].getBoundingClientRect().left, last=buttons.at(-1).getBoundingClientRect().right;
    return Math.min(bars.length-1,Math.max(0,Math.floor((e.clientX-first)*bars.length/(last-first))));
  };
  function select(i){
    hint.textContent=label(bars[i]);
    buttons.forEach((b,j)=>b.classList.toggle('selected',start>=0&&j>=Math.min(i,start)&&j<=Math.max(i,start)));
  }
  chart.onpointerdown=e=>{
    if(e.button!==0)return;
    start=bin(e);chart.setPointerCapture(e.pointerId);select(start);
  };
  chart.onpointermove=e=>select(bin(e));
  chart.onpointerup=e=>{
    if(start<0)return;
    const end=bin(e);
    const left=Math.min(start,end),right=Math.max(start,end);
    start=-1;zoom(bars[left].from,bars[right].to);
  };
  chart.onpointercancel=chart.onpointerleave=()=>{
    start=-1;buttons.forEach(b=>b.classList.remove('selected'));hint.textContent='点击或拖选以缩小范围，红色为错误';
  };
  buttons.forEach((button,i)=>{
    $('i',button).style.setProperty('--h',(bars[i].count?Math.max(8,bars[i].count/peak*100):3)+'%');
    // Only the share of errors is red, but one among many must still show.
    if(bars[i].errors)$('i',button).style.setProperty('--e',Math.max(8,bars[i].errors/bars[i].count*100)+'%');
    button.onfocus=()=>select(i);
    button.onclick=e=>{if(e.detail===0)zoom(bars[i].from,bars[i].to);};
    button.onkeydown=e=>{
      if(!['ArrowRight','ArrowLeft'].includes(e.key))return;
      e.preventDefault();
      const next=buttons[Math.min(buttons.length-1,Math.max(0,i+(e.key==='ArrowRight'?1:-1)))];
      button.tabIndex=-1;next.tabIndex=0;next.focus();
    };
  });
}

// Each refresh counts as a query, so it is not too frequent and does not go on
// for someone who has left.
const refreshEvery=30000, refreshFor=20*60000, maxDownload=5000;

function downloadDialog(query,total){
  const d=dialog({title:'下载检索结果',desc:`当前条件匹配 ${num(total)} 条`+(total>maxDownload?`，只下载最新的 ${num(maxDownload)} 条。需要更多时请缩小时间范围，分几次下载。`:'。'),body:`<form>
    <label class="field">格式<select class="select" name="format"><option value="csv">CSV（用 Excel 等表格软件打开）</option><option value="ndjson">NDJSON（保留原始内容，供程序处理）</option></select></label>
    <p class="muted">文件包含未脱敏的原文和属性，请妥善保管。较大的日志只含开头的预览，并标记 truncated。CSV 中以 =、+、-、@ 开头的内容前会加一个单引号，防止被当作公式执行。下载计一次查询。</p>
    ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--primary" type="submit">下载</button></div></form>`});
  const ctl=new AbortController();
  d.addEventListener('close',()=>ctl.abort(),{once:true});
  onForm($('form',d),async({format})=>{
    const {q,filters,services,levels,from,to}=query;
    const file=await api('logs/download','POST',{q,filters,services,levels,from,to,format},ctl.signal);
    if(!d.open)return;
    saveFile(file,`cairn-logs-${stamp(new Date()).replace(/[ :]/g,'-')}.${format}`);
    d.finish();toast('已下载');
  });
}

const baseFields=['trace_id','log_id','message','service','level'];
function addFilter(f={field:'trace_id',value:'',op:'='}){
  const el=document.createElement('div');
  el.className='filter-row';
  el.innerHTML=`<input class="input mono" list="fields" placeholder="attributes.user_id" aria-label="过滤字段" required value="${esc(f.field)}">
    <select class="select" aria-label="比较条件">${options([['=','等于'],['!=','不等于'],['contains','包含']],f.op)}</select>
    <input class="input mono" placeholder="输入值" aria-label="字段值" value="${esc(f.value)}" required>
    <button type="button" class="icon-btn" aria-label="移除筛选">${ico('x')}</button>`;
  $('#filters').append(el);
  $('button',el).onclick=()=>{el.remove();$('#add-filter').focus();};
  return el;
}
function selected(group){
  return $$('button[aria-pressed=true]',$(group)).map(b=>b.value);
}
function readState(){
  if(!$('#query').reportValidity())throw new Error('请填写完整的时间范围和筛选条件。');
  const state={q:$('#log-q').value,range:$('#range').value,services:selected('#services'),levels:selected('#levels'),filters:[]};
  if(state.range==='custom'){
    state.from=new Date($('#from').value).toISOString();
    state.to=new Date($('#to').value).toISOString();
    if(state.from>=state.to)throw new Error('开始时间必须早于结束时间。');
  }
  for(const el of $$('.filter-row')){
    const [field,value]=$$('input',el);
    const key=field.value.trim();
    if(!key||key==='attributes.')throw new Error('请填写属性名，例如 attributes.user_id。');
    state.filters.push({field:baseFields.includes(key)||key.startsWith('attributes.')?key:'attributes.'+key,op:$('select',el).value,value:value.value});
  }
  return state;
}
function request(state){
  const {q,services,levels,range,filters}=state;
  const now=Date.now();
  const seconds=ranges.find(r=>r[0]===range)?.[2]||3600;
  const [from,to]=range==='custom'?[state.from,state.to]:[new Date(now-seconds*1000).toISOString(),new Date(now).toISOString()];
  return {q,filters,services,levels,from,to,limit:50};
}
function highlightRange(){
  for(const b of $$('#ranges button'))b.setAttribute('aria-pressed',String(b.value===$('#range').value));
}
function inputTime(date){
  return localTime(date,true)+'.'+String(new Date(date).getMilliseconds()).padStart(3,'0');
}
function custom(from,to){
  $('#custom').hidden=false;
  $('#range').value='custom';
  highlightRange();
  $('#from').disabled=$('#to').disabled=false;
  $('#from').value=inputTime(from);$('#to').value=inputTime(to);
}
function shortcuts(){
  highlightRange();
  const other=$('#range').value==='custom';
  $('#custom').hidden=!other;
  $('#from').disabled=$('#to').disabled=!other;
  if(other&&!$('#from').value)custom(Date.now()-3600000,Date.now());
}

// Keep common choices one click away. Extra levels and large service
// catalogs remain available without pushing the results off screen.
function choices(group,values,active,limit,run){
  const el=$(group);
  const defaults=values.slice(0,limit);
  const visible=Array.from(new Set([...defaults,...active]));
  const button=v=>`<button type="button" class="chip" value="${esc(v)}" aria-pressed="${active.includes(v)}">${esc(v)}</button>`;
  el.innerHTML=visible.map(button).join('');
  function toggle(b){
    const checked=b.getAttribute('aria-pressed')==='true';
    b.setAttribute('aria-pressed',String(!checked));
    run();
  }
  for(const b of $$('button',el))b.onclick=()=>toggle(b);
  const other=values.filter(v=>!visible.includes(v));
  if(!other.length)return;
  const isService=group==='#services';
  const label=isService?'更多服务':'更多级别';
  el.insertAdjacentHTML('beforeend',`<select class="select chip-select" aria-label="${label}">${options([['',label],...other])}</select>`);
  const select=$('select',el);
  select.onchange=()=>{
    if(!select.value)return;
    const value=select.value;
    select.before(Object.assign(document.createElement('button'),{className:'chip',type:'button',value,textContent:value}));
    const b=select.previousElementSibling;
    select.remove(select.selectedIndex);
    if(select.length===1)select.remove();
    else select.selectedIndex=0;
    b.onclick=()=>toggle(b);
    b.focus();
    toggle(b);
  };
}

export async function mount(root) {
  const {services}=await api('services');
  root.innerHTML=pageHead('日志','搜索消息和属性，打开任意一条日志查看详情。',`
    <button id="live" class="btn btn--secondary" type="button" aria-pressed="false">自动刷新</button>
    <button id="save" class="btn btn--secondary">${ico('check')}保存视图</button>
    <button id="share" class="btn btn--secondary" type="button">${ico('copy')}复制链接</button>
    <button id="ask" class="btn btn--secondary">${ico('sparkle')}用自然语言提问</button>`)+
   `<section class="panel log-panel">
    <form id="query" class="log-toolbar" role="search" autocomplete="off">
      <div class="log-toolbar__row">
        <div class="search-box">${ico('search')}<input type="search" id="log-q" class="input" aria-label="搜索日志" maxlength="512" placeholder="搜索关键词，例如 timeout"><kbd>/</kbd></div>
        <input type="hidden" id="range" value="24h">
        <div class="segmented" role="group" id="ranges" aria-label="时间范围">${ranges.map(([key,name])=>`<button type="button" value="${key}">${name}</button>`).join('')}</div>
        <button class="btn btn--secondary" id="more" type="button" aria-expanded="false" aria-controls="choices">${ico('filter')}<span>筛选</span></button>
        <button class="btn btn--primary" type="submit">搜索</button>
      </div>
      <div class="two-fields" id="custom" hidden>
        <label class="field">开始时间<input class="input" type="datetime-local" step="any" id="from" required disabled></label>
        <label class="field">结束时间<input class="input" type="datetime-local" step="any" id="to" required disabled></label>
      </div>
      <div class="log-toolbar__row" id="choices">
        <div class="chips" role="group" id="levels" aria-label="按级别筛选，可多选"></div>
        <div class="chips" role="group" id="services" aria-label="按服务筛选，可多选"></div>
        <button id="add-filter" class="btn btn--secondary btn--sm" type="button">${ico('filter')}添加筛选</button>
        <button class="btn btn--ghost btn--sm" type="button" id="clear">清除</button>
      </div>
      <datalist id="fields">${options([...baseFields,'attributes.user_id','attributes.env','attributes.parse_error','attributes.cairn.source_id'])}</datalist>
      <div id="filters" class="flow compact"></div>${alertBox}
    </form>
    <section id="results" aria-label="检索结果">${busy()}</section></section>`;
  const form=$('#query'),result=$('#results'),alert=$('[role=alert]',form);
  const stack=[];
  let current,shown,controller,views;
  let liveTimer,liveUntil=0;
  const live=$('#live');
  function stopLive(why=''){
    clearInterval(liveTimer);liveTimer=undefined;
    live.setAttribute('aria-pressed','false');live.textContent='自动刷新';
    if(why)toast('自动刷新已停止','info',why);
  }
  live.onclick=()=>{
    if(liveTimer)return stopLive();
    if($('#range').value==='custom'){toast('请先选择最近一段时间','info','固定的时间范围不会出现新日志。');return;}
    liveUntil=Date.now()+refreshFor;
    live.setAttribute('aria-pressed','true');live.textContent='停止刷新 · 每 30 秒';
    toast('已开始自动刷新','success','每次刷新计一次查询，20 分钟后自动停止。');
    run();
    liveTimer=setInterval(()=>{
      if(!live.isConnected)return clearInterval(liveTimer);
      if(Date.now()>liveUntil)return stopLive('已刷新 20 分钟。需要继续时请再次开启。');
      // Leave the page alone while it is hidden or being read.
      if(document.hidden||$('dialog[open]')||stack.length||result.getAttribute('aria-busy')||result.contains(document.activeElement))return;
      search('',false,true);
    },refreshEvery);
  };
  async function search(cursor='',reuse=false,quiet=false){
    controller?.abort();
    controller=new AbortController();
    const {signal}=controller;
    alert.hidden=true;
    try{
      // A refresh repeats the last search, not what is being typed.
      if(quiet)current=request(shown);
      else if(!reuse){shown=readState();current=request(shown);views.mark(shown);history.replaceState(null,'',location.pathname+searchAddress(shown));}
      if(shown.range==='custom'&&liveTimer)stopLive();
      if(!quiet)result.innerHTML=busy();
      result.setAttribute('aria-busy','true');
      const q={...current,cursor};
      const data=await api('logs/search','POST',q,signal);
      if(signal.aborted)return;
      result.innerHTML=`<div id="bars"></div>
        <div class="query-stats" role="status">
          <span>匹配 <strong>${num(data.total)}</strong> 条</span><span>扫描 <strong>${bytes(data.scanned_bytes)}</strong> · ${data.file_count} 个文件</span>
          <span>耗时 <strong>${num(data.took_ms)} ms</strong></span>
          ${data.rows.length&&can('download')?'<button class="btn btn--link" id="download">下载结果</button>':''}<button class="btn btn--link" id="sql">${ico('terminal')}等价 SQL</button>
        </div>
        ${data.rows.length?`<div class="log-list" aria-label="日志列表">${data.rows.map((r,i)=>logButton(r,i,q.q)).join('')}</div>`:
          empty('没有匹配的日志','请检查时间范围、服务名称和关键词，或清除筛选条件。','<button class="btn btn--secondary" id="reset">清除并显示最近 24 小时</button>','search')}`;
      histogram($('#bars'),data.histogram,(from,to)=>{
        const end=new Date(to).getTime();
        custom(from,end+(end<=new Date(from).getTime()||/\.\d{4,}Z$/.test(to)?1:0));
        run();
      });
      if($('#download'))$('#download').onclick=()=>downloadDialog(q,data.total);
      $('#sql').onclick=()=>{
        const d=dialog({title:'等价 SQL',desc:'基于当前筛选条件生成，时间使用 UTC。',wide:true,body:codeBlock('DuckDB · logs',data.sql)});
        bindCopy(d);
      };
      $$('.log-row',result).forEach((b,i)=>b.onclick=()=>details(data.rows[i],data.sql,q));
      if($('#reset'))$('#reset').onclick=()=>apply({range:'24h'});
      pager(result,cursor,data.next_cursor,(direction,next)=>{
        if(direction>0){stack.push(cursor);search(next,true);}
        else search(stack.pop(),true);
      });
    }catch(err){
      if(!signal.aborted){
        if(liveTimer)stopLive();
        showError(alert,err);
        result.innerHTML='<div class="actions-row panel__body"><button class="btn btn--secondary" id="retry">重新搜索</button></div>';
        $('#retry').onclick=run;
      }
    }finally{if(!signal.aborted)result.removeAttribute('aria-busy');}
  }
  // A narrow screen folds the choices away, so that logs show without scrolling.
  const more=$('#more');
  more.onclick=()=>more.setAttribute('aria-expanded',String(form.classList.toggle('is-open')));
  function run(){
    const n=selected('#levels').length+selected('#services').length;
    $('span',more).textContent=n?`筛选 ${n}`:'筛选';
    more.setAttribute('aria-label',n?`筛选，已选 ${n} 项`:'筛选级别和服务');
    stack.length=0;return search();
  }
  function apply(state){
    $('#log-q').value=state.q||'';
    const chosenServices=Array.isArray(state.services)?state.services:[state.service];
    const chosenLevels=Array.isArray(state.levels)?state.levels:[state.level];
    choices('#levels',['ERROR','WARN','INFO','DEBUG','TRACE','FATAL','UNKNOWN'],chosenLevels.filter(v=>levels.includes(v)),4,run);
    choices('#services',services,chosenServices.filter(v=>typeof v==='string'&&v),4,run);
    $('#range').value=ranges.some(r=>r[0]===state.range)?state.range:'24h';
    if(state.range==='custom'&&state.from&&state.to)custom(state.from,state.to);
    shortcuts();$('#filters').replaceChildren();
    (state.filters||[]).forEach(f=>addFilter(f));
    return run();
  }
  form.onsubmit=e=>{e.preventDefault();run();};
  $('#add-filter').onclick=()=>{
    if($$('.filter-row').length>=14){showError(alert,new Error('最多可添加 14 个字段筛选。'));return;}
    const input=$('input',addFilter());input.focus();input.select();
  };
  for(const b of $$('#ranges button'))b.onclick=()=>{
    $('#range').value=b.value;shortcuts();
    if(b.value==='custom')$('#from').focus();
    else run();
  };
  $('#clear').onclick=()=>apply({range:'24h'});
  $('#ask').onclick=()=>natural(services,apply);
  views=savedViews(readState,apply);
  $('#share').onclick=e=>task(e.currentTarget,alert,async()=>{
    const state=readState(),address=searchAddress(state);
    if(!address&&JSON.stringify(state).includes('cairn_'))throw new Error('请先移除查询中的密钥。');
    // The organisation is named for people who are in several.
    await copyText(location.origin+location.pathname+(session.email?'?org='+encodeURIComponent(session.tenant_id):'')+address,$('#share'));
  });
  // Someone pasted another link into this page.
  const follow=()=>{
    if(!result.isConnected)return window.removeEventListener('hashchange',follow);
    apply(readAddress(location.hash)||{range:'24h'});
  };
  window.addEventListener('hashchange',follow);
  const kept=readAddress(location.hash);
  if(kept){await apply(kept);return;}
  const params=new URLSearchParams(location.search),filters=[];
  if(params.get('source'))filters.push({field:'attributes.cairn.source_id',op:'=',value:params.get('source')});
  if(params.get('parser'))filters.push({field:'attributes.cairn.parser_id',op:'=',value:params.get('parser')});
  if(params.get('parse_error')==='true')filters.push({field:'attributes.parse_error',op:'=',value:'true'});
  if(params.get('focus'))$('#log-q').focus();
  const from=params.get('from'),to=params.get('to');
  const range=Date.parse(from)<Date.parse(to)?'custom':params.get('range');
  await apply({service:params.get('service'),levels:(params.get('levels')||params.get('level')||'').split(','),range,from,to,filters});
}
