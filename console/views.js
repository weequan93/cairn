import { $, $$, session, esc, ico, api, dialog, onForm, alertBox, toast, confirmAction, options, task } from './ui.js';
export const ranges=[['15m','15 分钟',900],['1h','1 小时',3600],['24h','24 小时',86400],['7d','7 天',604800],['custom','自定义',0]];

const digits={'零':0,'一':1,'两':2,'二':2,'三':3,'四':4,'五':5,'六':6,'七':7,'八':8,'九':9};
function amount(text){
  if(text==='半')return .5;
  if(/^\d+$/.test(text))return Number(text);
  const [tens,ones]=text.split('十');
  return ones===undefined?digits[text]||0:(tens?digits[tens]||0:1)*10+(digits[ones]||0);
}
const units=[[/^(?:分|m)/i,60,'分钟'],[/^(?:小时|钟头|h)/i,3600,'小时'],[/^(?:天|d)/i,86400,'天'],[/^(?:周|星期|礼拜|w)/i,604800,'周'],[/^(?:月|mo)/i,2592000,'个月']];

// The period a question names. Without one it is the last hour.
export function period(sentence,now=Date.now()){
  const found=sentence.match(/(\d+|[零一两二三四五六七八九十]+|半)\s*个?\s*(分钟?|小时|钟头|天|周|星期|礼拜)/)
    ||sentence.match(/(\d+|[一两二三四五六七八九十]+|半)\s*个\s*(月)/)
    ||sentence.match(/(\d+)\s*(months?|minutes?|mins?|hours?|hrs?|days?|weeks?|[mhdw])\b/i);
  const count=found?amount(found[1]):0;
  if(count){
    const [,size,name]=(/^mo/i.test(found[2])?units[4]:units.find(([re])=>re.test(found[2])));
    const seconds=Math.round(count*size), preset=ranges.find(r=>r[2]===seconds);
    if(preset)return {range:preset[0]};
    return {range:'custom',from:new Date(now-seconds*1000).toISOString(),to:new Date(now).toISOString(),
      label:'最近 '+(count===.5?'半'+name:count+' '+name)};
  }
  const midnight=back=>{const d=new Date(now);d.setHours(0,0,0,0);d.setDate(d.getDate()-back);return d.toISOString();};
  if(/前天/.test(sentence))return {range:'custom',from:midnight(2),to:midnight(1),label:'前天'};
  if(/昨[天日晚]|yesterday/i.test(sentence))return {range:'custom',from:midnight(1),to:midnight(0),label:'昨天'};
  if(/今[天日早]|today/i.test(sentence))return {range:'custom',from:midnight(0),to:new Date(now).toISOString(),label:'今天'};
  if(/week|本周|这周/i.test(sentence))return {range:'7d'};
  if(/\bday\b/i.test(sentence))return {range:'24h'};
  return {range:'1h'};
}

function interpret(sentence,services){
  const match=re=>sentence.match(re)?.[1]||'';
  const level=Object.entries({ERROR:/错误|报错|异常|error/i,WARN:/警告|告警|warn/i,INFO:/信息|info/i,FATAL:/致命|fatal/i,DEBUG:/调试|debug/i,TRACE:/\btrace\b/i}).find(([,r])=>r.test(sentence))?.[0]||'';
  const service=services.slice().sort((a,b)=>b.length-a.length).find(s=>sentence.toLowerCase().includes(s.toLowerCase()))||'';
  const trace=match(/trace_id\s*[:=]?\s*([\w.-]+)/i);
  const filters=trace?[{field:'trace_id',op:'=',value:trace}]:[];
  const q=match(/["“「']([^"”」']+)["”」']/)||match(/(?:包含|关键词|含有|搜索)\s*([^\s，。]+)/)||match(/\b(timeout|failed|denied|refused|panic|exception)\b/i);
  return {...period(sentence),service,level,q,filters};
}
export function natural(services,apply){
  const d=dialog({title:'用自然语言提问',desc:'在本地识别时间、服务、级别和引号内的关键词。确认后再执行查询。',body:`<form>
    <label class="field">想查什么？<textarea name="text" class="textarea" required maxlength="512" placeholder="过去 24 小时 payments 服务包含 “timeout” 的错误"></textarea></label>
    ${session.local_model?`<div><button class="btn btn--secondary btn--sm" type="button" id="ask-model">请本地模型分析</button>
      <p class="field__hint">仅在点击后，服务器才将脱敏的问题和候选服务名交给本机模型。</p></div>`:''}
    <div id="understood"></div>${alertBox}
    <div class="modal__foot"><button class="btn btn--ghost" data-close type="button">取消</button><button class="btn btn--primary" type="submit">应用并搜索</button></div></form>`});
  const input=$('textarea',d);
  let fromModel=null;
  const preview=()=>{
    const state=fromModel||interpret(input.value,services);
    $('#understood',d).innerHTML=`<div class="flow compact"><strong>${fromModel?'本地模型建议':'我理解为'}</strong><div class="actions-row">
      ${[state.label||'最近 '+ranges.find(r=>r[0]===state.range)[1],state.service||'全部服务',state.level||'全部级别',state.q?'包含 “'+state.q+'”':'',state.filters[0]?.value?'Trace '+state.filters[0].value:''].filter(Boolean).map(v=>`<span class="badge">${esc(v)}</span>`).join('')}</div></div>`;
    return state;
  };
  input.oninput=()=>{fromModel=null;preview();};
  if(session.local_model)$('#ask-model',d).onclick=e=>task(e.currentTarget,$('[role=alert]',d),async()=>{
    const text=input.value.trim();
    if(!text)throw new Error('请先输入待查询的问题。');
    const apply=$('button[type=submit]',d);
    apply.disabled=true;
    try{
      const proposed=await api('assist/filters','POST',{text});
      if(d.open&&input.value.trim()===text){fromModel=proposed;preview();}
    }finally{apply.disabled=false;}
  });
  preview();
  onForm($('form',d),async()=>{const state=preview();d.finish();apply(state);});
}

const secretLike=state=>/cairn_[wrbh]_[a-zA-Z0-9_-]{12}/i.test(JSON.stringify(state));

// A search in the address survives a reload and can be passed on. It follows the
// # so that browsers never send it to a server, where it could end up in logs.
export function searchAddress(state){
  if(secretLike(state))return '';
  const out=new URLSearchParams();
  if(state.q)out.set('q',state.q);
  if(state.range!=='24h')out.set('range',state.range);
  if(state.range==='custom'){out.set('from',state.from);out.set('to',state.to);}
  if(state.levels.length)out.set('levels',state.levels.join(','));
  for(const s of state.services)out.append('service',s);
  for(const f of state.filters)out.append('filter',JSON.stringify([f.field,f.op,f.value]));
  return out.size?'#'+out:'';
}
export function readAddress(hash){
  const p=new URLSearchParams(hash.replace(/^#/,''));
  if(!['q','range','levels','service','filter'].some(k=>p.has(k)))return null;
  const from=p.get('from'),to=p.get('to'),custom=Date.parse(from)<Date.parse(to);
  const range=p.get('range')==='custom'&&!custom?'24h':p.get('range')||'24h';
  const filters=p.getAll('filter').slice(0,14).flatMap(raw=>{
    try{
      const f=JSON.parse(raw);
      return Array.isArray(f)&&f.length===3&&f.every(v=>typeof v==='string')?[{field:f[0],op:f[1],value:f[2]}]:[];
    }catch{return [];}
  });
  return {q:(p.get('q')||'').slice(0,512),range,from,to,levels:(p.get('levels')||'').split(','),services:p.getAll('service'),filters};
}

export function savedViews(read,apply){
  // People and organisations can share a browser. Views saved before they were
  // kept apart have no known owner; only the instance's local accounts adopt them.
  const storageKey=JSON.stringify(['cairn.views.v2',session.tenant_id,session.email||session.role]);
  const former=!session.email&&session.tenant_id==='tenant_default'?JSON.stringify(['cairn.views.v1',session.project,session.environment,session.role]):'';
  let saved=[];
  try{
    const value=JSON.parse(localStorage.getItem(storageKey)||former&&localStorage.getItem(former)||'[]');
    if(Array.isArray(value))saved=value.filter(v=>v&&typeof v.name==='string'&&v.state&&Array.isArray(v.state.filters)).slice(0,50);
  }catch{}
  const box=document.createElement('section');
  box.className='side-views';box.setAttribute('aria-label','已保存视图');
  $('.side-nav').after(box);
  let shown='';
  // What a view will search for, so it can be told apart without opening it.
  const summary=s=>[
    s.range==='custom'?'自定义时间':'最近 '+(ranges.find(r=>r[0]===s.range)||ranges[2])[1],
    ...(s.levels||[s.level]),...(s.services||[s.service]),s.q?'“'+s.q+'”':'',
    ...s.filters.map(f=>f.field.replace(/^attributes\./,'')+' '+f.op+' '+f.value)
  ].filter(Boolean).join(' · ');
  function mark(state){
    if(state)shown=JSON.stringify(state);
    $$('.side-view',box).forEach((button,i)=>{
      if(JSON.stringify(saved[i].state)===shown)button.setAttribute('aria-current','true');
      else button.removeAttribute('aria-current');
    });
  }
  function sync(){
    box.innerHTML=`<div class="side-nav__label">已保存视图</div>`+(saved.length?`<ul>${saved.map(v=>{
      const text=summary(v.state);
      return `<li><button type="button" class="side-view" title="${esc(v.name+'\n'+text)}"><strong>${esc(v.name)}</strong><span>${esc(text)}</span></button></li>`;
    }).join('')}</ul>`:'<p class="side-views__empty">还没有保存的视图</p>');
    $$('.side-view',box).forEach((button,i)=>button.onclick=()=>{
      if($('.app.is-side-open'))$('#hide-menu').click();
      apply(saved[i].state);
    });
    mark();
  }
  function save(next){
    try{localStorage.setItem(storageKey,JSON.stringify(next));}
    catch{throw new Error('无法在浏览器中保存视图，请检查本地存储权限与可用空间。');}
    saved=next;sync();
  }
  sync();
  $('#save').onclick=()=>{
    const d=dialog({title:'保存视图',desc:'搜索词与筛选条件会以明文保存在此浏览器，请勿包含密码、密钥或个人信息。',body:`<form autocomplete="off">
      <label class="field">视图名称<input name="name" required maxlength="64" class="input" placeholder="支付服务的错误"></label>
      <div id="stored"></div>${alertBox}<div class="modal__foot"><button class="btn btn--ghost" data-close type="button">取消</button>
      <button class="btn btn--primary" type="submit">保存视图</button></div></form>`});
    const stored=$('#stored',d);
    function refresh(){
      stored.innerHTML=saved.map((v,i)=>`<div class="list-line"><span>${esc(v.name)}</span><button type="button" data-index="${i}" class="btn btn--link is-danger">移除</button></div>`).join('');
      $$('button',stored).forEach(button=>button.onclick=async()=>{
        if(await confirmAction('移除保存的视图？','将从此浏览器删除这组查询条件。','移除视图')){
          try{save(saved.filter((_,i)=>i!==Number(button.dataset.index)));refresh();}
          catch(err){$('[role=alert]',d).hidden=false;$('[role=alert]',d).textContent=err.message;}
        }
      });
    }
    refresh();
    onForm($('form',d),async data=>{
      const name=data.name.trim();
      if(!name)throw new Error('请填写视图名称。');
      const state=read();
      if(secretLike({name,state}))throw new Error('请先移除查询中的密钥。');
      if(saved.some(v=>v.name===name)&&!await confirmAction('替换同名视图？','该名称已存在，继续会替换已保存的筛选条件。','替换视图',false))return;
      const next=[{name,state},...saved.filter(v=>v.name!==name)];
      if(next.length>50)throw new Error('最多可保存 50 个视图，请先移除不再使用的视图。');
      save(next);d.finish();toast('已保存视图');
    });
  };
  return {mark};
}
