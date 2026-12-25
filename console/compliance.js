import { $, $$, api, esc, ico, num, stamp, localTime, bytes, pageHead, empty, table, busy, pages, toast,
  dialog, confirmAction, onForm, alertBox, task, info, options, pairList, codeBlock, actionName, actorName, objectName, detailText } from './ui.js';

const stages=[['registered','已登记'],['hidden','已对查询隐藏'],['rewriting','重写中'],['completed','已完成']];
const types=[['','全部类型'],['ai_query','AI 查询'],['human_query','人工 API 查询'],['console_query','控制台查询'],['model_assist','本地模型建议'],
  ['oidc_login','单点登录'],['login','密码登录'],['logout','退出'],['sessions','退出其他设备'],['key','密钥操作'],['key_create','创建密钥'],['key_rotate','轮换密钥'],['key_revoke','吊销密钥'],
  ['tenant_invite','邀请'],['tenant_member','成员变更'],['source','数据源'],['parser','解析规则'],['alert','告警'],['retention','留存策略'],['deletion','删除请求'],
  ['billing','付款与单价'],['subscription_update','订阅变更'],['quota','用量提醒'],['organisation','组织导出与注销'],['audit_export','审计导出']];
function stageLine(status){
  const index=stages.findIndex(([v])=>v===status);
  return `<div class="stage-track">${stages.map(([,name],i)=>`<span class="${i<=index&&index===3||i<index?'done':i===index?'now':''}" ${i===index?'aria-current="step"':''}>${name}</span>`).join('')}</div>`;
}
function record(item){
  const p=item.predicate;
  return `<section class="record">
    <div class="list-line"><strong class="mono">${esc(p.field)} = ${esc(p.value)}</strong>${item.completed_at?`<button class="btn btn--secondary btn--sm" data-json="${esc(item.id)}">下载记录</button>`:''}</div>
    <small class="muted">${esc(p.service||'全部服务')} · ${stamp(p.from)} 至 ${stamp(p.to)} · ${num(item.matched_rows)} 条，${num(item.matched_files)} 个文件（${bytes(item.matched_bytes)}）</small>
    ${stageLine(item.status)}
    <small class="muted">${esc(item.created_by_email||item.created_by)} 于 ${stamp(item.created_at)} 登记${item.completed_at?' · '+stamp(item.completed_at)+' 完成':''}</small>
  </section>`;
}
function download(item){
  const link=document.createElement('a');
  link.href=URL.createObjectURL(new Blob([JSON.stringify(item,null,2)],{type:'application/json'}));
  link.download='cairn-'+item.id+'.json';document.body.append(link);link.click();link.remove();
  setTimeout(()=>URL.revokeObjectURL(link.href),5000);
}
function filters(data){
  const params=new URLSearchParams();
  if(data.from&&data.to&&data.from>=data.to)throw new Error('开始时间必须早于结束时间。');
  if(data.type)params.set('type',data.type);
  if(data.actor.trim())params.set('actor',data.actor.trim());
  for(const key of ['from','to'])if(data[key])params.set(key,new Date(data[key]).toISOString());
  return params;
}
function auditDetail(row){
  let text=row.detail;
  try{text=JSON.stringify(JSON.parse(text),null,2);}catch{text=detailText(text);}
  dialog({title:'审计详情',wide:true,body:pairList([['发生时间',stamp(row.ts)],['操作人',actorName(row)],['操作人 ID',row.actor||'—'],['来源 IP',row.source_ip||'—'],['操作类型',`${actionName(row.type)}（${row.type}）`],['对象',objectName(row)],['对象 ID',row.object]])+codeBlock('记录 #'+row.id,text,false)});
}
function setupAudit(){
  const form=$('#audit-filter');
  let params=new URLSearchParams();
  const load=pages($('#audit-list'),async cursor=>{
    const {items,next_cursor}=await api('audit?'+params+'&cursor='+encodeURIComponent(cursor));
    return {html:items.length?table(['时间','类型','操作人 / 来源 IP','对象','操作'],items.map((row,i)=>`<tr>
      <td class="mono">${stamp(row.ts)}</td><td><span class="badge audit-type">${esc(actionName(row.type))}</span></td>
      <td><span class="bounded">${esc(actorName(row))}</span><span class="cell-sub mono">${esc(row.source_ip||'—')}</span></td>
      <td><span class="bounded">${esc(objectName(row))}</span></td><td><button class="btn btn--link" data-index="${i}">详情</button></td></tr>`).join('')):
      empty('暂无匹配的记录','尝试扩大时间范围，或选择全部操作类型。','<button class="btn btn--secondary" data-clear>清除筛选</button>','shield'),next_cursor,
      bind:target=>{
        $$('[data-index]',target).forEach(b=>b.onclick=()=>auditDetail(items[Number(b.dataset.index)]));
        const reset=$('[data-clear]',target);
        if(reset)reset.onclick=()=>{form.reset();form.requestSubmit();};
      }};
  });
  onForm(form,async data=>{params=filters(data);await load(true);});
  $('#export').onclick=e=>task(e.currentTarget,$('[role=alert]',form),async()=>{
    const query=filters(Object.fromEntries(new FormData(form)));
    query.set('format','csv');
    const link=document.createElement('a');
    link.href='/api/v1/audit?'+query;link.download='cairn-audit.csv';link.click();
  });
  return load;
}

function setupDeletions(){
  const form=$('#del-form'),estimate=$('#estimate');
  let timer,generation=0;
  const cancel=()=>{clearTimeout(timer);};
  const load=pages($('#requests'),async cursor=>{
    cancel();
    const {items,next_cursor}=await api('deletions?cursor='+encodeURIComponent(cursor));
    return {html:items.length?items.map(record).join(''):empty('暂无删除请求','登记后，可以在这里跟踪文件重写进度并下载完成记录。','','shield'),next_cursor,
      bind:target=>{
        $$('[data-json]',target).forEach(b=>b.onclick=()=>download(items.find(item=>item.id===b.dataset.json)));
        if(!$('#pane-del').hidden&&!document.hidden&&items.some(item=>!item.completed_at)){
          timer=setTimeout(()=>load(),2500);
        }
      }};
  });
  $('#check-requests').onclick=()=>load();
  window.addEventListener('pagehide',cancel);
  document.addEventListener('visibilitychange',()=>{if(document.hidden)cancel();else if(!$('#pane-del').hidden)load();});
  const clear=()=>{generation++;estimate.replaceChildren();};
  form.oninput=clear;
  onForm(form,async data=>{
    const predicate={field:data.field.trim(),op:'=',value:data.value,from:new Date(data.from).toISOString(),to:new Date(data.to).toISOString(),service:data.service};
    if(predicate.from>=predicate.to)throw new Error('开始时间必须早于结束时间。');
    clear();
    const current=generation;
    estimate.innerHTML=busy();
    let impact;
    try{impact=await api('deletions/estimate','POST',predicate);}
    finally{if(generation===current)estimate.replaceChildren();}
    if(current!==generation)return;
    const {matched_rows,matched_files,matched_bytes,scanned_bytes,indexed,estimate_token}=impact;
    const summary=`命中 ${num(matched_rows)} 条日志，将处理 ${num(matched_files)} 个文件，共 ${bytes(matched_bytes)}。`;
    estimate.innerHTML=`<div class="flow estimate">
      <div><strong>${esc(summary)}</strong><p class="muted">预估扫描量 ${bytes(scanned_bytes)} · ${indexed?'使用索引':'未使用索引'}</p></div>
      ${!indexed?info('该字段没有可用索引，可能需要扫描大量文件。请尽量限定服务和时间范围。',true):''}
      ${matched_rows?' <div><button id="register" class="btn btn--danger">登记删除</button></div>':''}${alertBox}
    </div>`;
    if(!matched_rows)return;
    $('#register').onclick=e=>task(e.currentTarget,$('[role=alert]',estimate),async()=>{
      const message=`${predicate.service||'全部服务'}，${stamp(predicate.from)} 至 ${stamp(predicate.to)}，${predicate.field} = ${predicate.value}。${summary}登记后立即从新查询中隐藏，并在后台永久删除，无法撤销。`;
      if(!await confirmAction('确认按条件删除？',message,'登记并删除')||current!==generation)return;
      await api('deletions','POST',{predicate,confirm:true,estimate_token});
      clear();form.reset();toast('已登记，命中的日志已隐藏');await load(true);
    });
  });
  return {load,cancel};
}
export async function mount(root){
  const {services}=await api('services');
  const date=(name,text,value='',required=false)=>`<label class="field">${text}<input type="datetime-local" name="${name}" class="input" value="${value}" ${required?'required':''}></label>`;
  root.innerHTML=pageHead('合规与审计','按指定条件删除日志，追踪请求进度和操作历史。',`
    <div class="segmented" role="tablist" aria-label="合规与审计">
      <button role="tab" id="tab-del" aria-controls="pane-del">删除请求</button>
      <button role="tab" id="tab-audit" aria-controls="pane-audit">审计日志</button>
    </div>`)+
    `<div id="pane-del" role="tabpanel" aria-labelledby="tab-del" hidden>
     <section class="panel">
      <div class="panel__head"><div><h2>登记按内容删除</h2><p>条件精确匹配。登记时，命中的日志立即对控制台和 AI 的新查询隐藏。</p></div></div>
      <div class="panel__body">
       <form id="del-form" class="flow" autocomplete="off">
        <div class="two-fields">
         <label class="field">字段<input class="input mono" list="fields" name="field" placeholder="attributes.user_id" required value="attributes.user_id"></label>
         <datalist id="fields">${options(['attributes.user_id','trace_id','log_id','message','level','service','attributes.host','attributes.region'])}</datalist>
         <label class="field">匹配值<input class="input mono" name="value" required placeholder="例如 u_123"></label>
         ${date('from','开始时间',localTime(Date.now()-86400000),true)}${date('to','结束时间（不含）',localTime(Date.now()+60000),true)}
        </div>
        <div class="actions-row"><select name="service" class="select" aria-label="限定服务">${options([['','全部服务'],...services])}</select>
        <button type="submit" class="btn btn--secondary">${ico('search')}预估影响</button><span class="field__hint">预估不会删除数据。</span></div>
        ${alertBox}
       </form>
       <div id="estimate" aria-live="polite"></div>
      </div>
     </section>
     <section class="panel"><div class="panel__head"><h2>删除请求</h2><button id="check-requests" class="icon-btn" aria-label="刷新请求">${ico('replay')}</button></div><div id="requests">${busy()}</div></section>
    </div>
    <div id="pane-audit" role="tabpanel" aria-labelledby="tab-audit" hidden>
     <section class="panel"><div class="panel__head"><div><h2>审计日志</h2><p>只追加记录，不能在控制台内修改或删除。超过保留期的记录会自动清除，需要长期留存请定期导出。</p></div><button id="export" class="btn btn--secondary btn--sm">导出 CSV</button></div>
      <form class="log-toolbar" id="audit-filter">
        <div class="log-toolbar__row"><div class="search-box">${ico('search')}<input type="search" aria-label="操作人" class="input" name="actor" placeholder="按操作人的邮箱或 ID 搜索"></div>
        <select class="select" name="type" aria-label="操作类型">${options(types)}</select></div>
        <div class="actions-row align-end">${date('from','开始时间')+date('to','结束时间（不含）')}<button type="submit" class="btn btn--primary">筛选</button></div>
        ${alertBox}
      </form><div id="audit-list">${busy()}</div>
     </section>
    </div>`;
  const audit=setupAudit(),requests=setupDeletions();
  const tabs=$$('[role=tab]');
  function change(){
    const auditSelected=location.hash==='#audit';
    $('#pane-audit').hidden=!auditSelected;$('#pane-del').hidden=auditSelected;
    tabs.forEach((b,i)=>{
      const on=!!i===auditSelected;b.setAttribute('aria-selected',String(on));b.tabIndex=on?0:-1;
    });
    if(auditSelected){requests.cancel();return audit(true);}
    return requests.load(true);
  }
  tabs.forEach((tab,i)=>{
    tab.onclick=()=>{location.hash=i?'audit':'delete';};
    tab.onkeydown=e=>{
      if(['ArrowLeft','ArrowRight'].includes(e.key)){e.preventDefault();tabs[1-i].focus();tabs[1-i].click();}
    };
  });
  window.addEventListener('hashchange',change);
  await change();
}
