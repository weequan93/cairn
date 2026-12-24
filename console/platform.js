import { $, $$, api, esc, num, bytes, stamp, ago, pageHead, empty, table, busy, toast, dialog, confirmAction,
  onForm, alertBox, task, info, loadError, pairList } from './ui.js';

const statusNames={active:'正常',suspended:'已暂停',closing:'注销中',closed:'已删除'};
const subscriptionNames={free:'免费',active:'生效中',trialing:'试用中',past_due:'扣款失败',unpaid:'未付款',paused:'已暂停',canceled:'已取消',incomplete:'等待付款',incomplete_expired:'付款未完成'};
const limit=(used,max,format)=>format(used)+(max?' / '+format(max):'');

// What needs the operator's attention, worst first.
function problems(h){
  const out=[];
  if(!h.writer_lease_ok)out.push('写入租约已失效，本实例不应继续写入。');
  if(h.disk&&h.disk.available_bytes/h.disk.total_bytes<.15)out.push(`数据盘只剩 ${bytes(h.disk.available_bytes)}。`);
  if(h.archive&&!h.archive_ok)out.push('对象存储连接异常。');
  if(h.upload_failures)out.push(`启动以来归档上传失败 ${num(h.upload_failures)} 次。`);
  if(h.mirrored&&!h.mirror_ok)out.push('WAL 副本不可用。');
  if(h.wal_segments>100)out.push(`WAL 积压 ${num(h.wal_segments)} 段。`);
  if(h.failed_alert_deliveries)out.push(`过去 24 小时有 ${num(h.failed_alert_deliveries)} 条告警通知投递失败。`);
  if(h.overdue_purges)out.push(`${num(h.overdue_purges)} 个组织的数据删除逾期超过 1 小时，请查看服务日志。`);
  return out;
}

function health(h){
  const found=problems(h);
  return (found.length?found.map(p=>info(esc(p),true)).join(''):info('没有需要处理的问题。'))+pairList([
    ['数据盘',h.disk?`已用 ${bytes(h.disk.used_bytes)}，可用 ${bytes(h.disk.available_bytes)}`:'无法读取'],
    ['WAL 积压',`${num(h.wal_segments)} 段，${bytes(h.wal_bytes)}`],
    ['归档',h.archive?`${h.archive_ok?'已连接':'异常'}，${num(h.pending_uploads)} 个文件待上传，最近上传 ${stamp(h.last_upload)}`:'未启用'],
    ['WAL 副本',h.mirrored?(h.mirror_ok?'正常':'异常'):'未启用'],
    ['启动以来接收',`${num(h.accepted)} 条，拒绝 ${num(h.rejected)}，解析错误 ${num(h.parse_errors)}`]
  ]);
}

export async function mount(root) {
  root.innerHTML=pageHead('平台运营','本实例的组织、用量和运行状态。这里看不到其他组织的日志内容。',
    '<button class="btn btn--secondary" id="refresh">刷新</button>')+
    `<section class="panel"><div class="panel__head"><h2>运行状态</h2></div><div class="panel__body" id="health">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>组织</h2><p>本月用量按自然月（UTC）计算。</p></div></div><div id="organisations">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>平台审计</h2><p>运营账号做过的操作和系统执行的删除。</p></div></div><div id="platform-audit">${busy()}</div>
     <div class="panel__body"><button type="button" class="btn btn--secondary btn--sm" id="older" hidden>更早的记录</button></div></section>`;

  async function loadHealth(){
    const box=$('#health');
    try{box.innerHTML=health(await api('platform/health'));}
    catch(err){loadError(box,err,loadHealth);}
  }

  async function loadOrganisations(){
    const box=$('#organisations');
    let items;
    try{({items}=await api('platform/organizations'));}
    catch(err){loadError(box,err,loadOrganisations);return;}
    if(!items.length){box.innerHTML=empty('还没有组织','','','lock');return;}
    box.innerHTML=table(['组织','状态与套餐','本月写入','本月查询','已存储','最近写入','操作'],items.map((o,i)=>{
      const open=o.status==='active'||o.status==='suspended';
      const plan=o.plan?`${o.plan} · ${subscriptionNames[o.subscription_status]||o.subscription_status}`:'手工管理';
      return `<tr data-row="${i}">
        <td><strong>${esc(o.name)}</strong><br><span class="muted">${esc(o.owners||'没有所有者')} · ${num(o.members)} 人</span></td>
        <td>${esc(statusNames[o.status]||o.status)}${o.purge_after?`<br><span class="muted">${esc(stamp(o.purge_after))} 删除</span>`:''}<br><span class="muted">${esc(plan)}${o.writes_paused?' · 已停止写入':''}</span></td>
        <td>${esc(limit(o.month_bytes,o.quota.bytes_monthly,bytes))}<br><span class="muted">${num(o.month_events)} 条</span></td>
        <td>${esc(limit(o.month_queries,o.quota.queries_monthly,num))}</td>
        <td>${bytes(o.stored_bytes)}<br><span class="muted">${num(o.files)} 个文件</span></td>
        <td>${o.last_ingest?esc(ago(o.last_ingest)):'—'}</td>
        <td><div class="actions-row">${open&&!o.plan?'<button type="button" class="btn btn--secondary btn--sm" data-act="quota">额度</button>':''}
          ${open&&o.plan?'<span class="muted">额度随套餐</span>':''}
          ${open&&o.id!=='tenant_default'?`<button type="button" class="btn btn--${o.status==='active'?'danger':'secondary'} btn--sm" data-act="status">${o.status==='active'?'暂停':'恢复'}</button>`:''}</div></td></tr>`;
    }).join(''));
    $$('[data-act]',box).forEach(button=>button.onclick=()=>{
      const o=items[button.closest('[data-row]').dataset.row];
      if(button.dataset.act==='quota')editQuota(o);else setStatus(button,o);
    });
  }

  async function setStatus(button,o){
    const suspend=o.status==='active';
    if(!await confirmAction(suspend?'暂停这个组织？':'恢复这个组织？',
      suspend?`「${o.name}」的成员、写入密钥和查询密钥会立即无法使用，数据保留。所有者仍可导出和注销。${o.plan&&o.subscription_status!=='free'?'Stripe 停止后续扣款，已付的费用不会自动退还。':''}`:`「${o.name}」会恢复写入和查询${o.plan&&o.subscription_status!=='free'?'，并恢复扣款':''}。`,
      suspend?'暂停':'恢复',suspend))return;
    await task(button,null,async()=>{
      const out=await api('tenants/'+encodeURIComponent(o.id),'PUT',{status:suspend?'suspended':'active'});
      if(out.billing_pending)toast(suspend?'已暂停':'已恢复','error','Stripe 暂时没有响应，扣款状态稍后自动更新。');
      else toast(suspend?'已暂停':'已恢复');
      await Promise.all([loadOrganisations(),loadAudit()]);
    });
  }

  function editQuota(o){
    const q=o.quota;
    const field=(name,label,value)=>`<label class="field">${label}<input class="input" type="number" name="${name}" min="0" step="any" required value="${value}"></label>`;
    const d=dialog({title:'修改每月额度',desc:'组织：'+o.name+'。填 0 表示不限。',body:`<form autocomplete="off">
      ${field('gb','写入量（GB）',(q.bytes_monthly||0)/1e9)}${field('events','日志条数',q.events_monthly||0)}${field('queries','查询次数',q.queries_monthly||0)}
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
      <button class="btn btn--primary" type="submit">保存</button></div></form>`});
    onForm($('form',d),async data=>{
      await api('quota?tenant='+encodeURIComponent(o.id),'PUT',{
        bytes_monthly:Math.round(Number(data.gb)*1e9),events_monthly:Math.round(Number(data.events)),queries_monthly:Math.round(Number(data.queries)),
        events_soft_percent:q.events_soft_percent,bytes_soft_percent:q.bytes_soft_percent,queries_soft_percent:q.queries_soft_percent});
      d.finish();toast('额度已更新');
      await Promise.all([loadOrganisations(),loadAudit()]);
    });
  }

  let cursor='',records=[];
  async function loadAudit(more=false){
    const box=$('#platform-audit');
    let page;
    try{page=await api('platform/audit'+(more?'?cursor='+encodeURIComponent(cursor):''));}
    catch(err){loadError(box,err,()=>loadAudit(more));return;}
    records=more?records.concat(page.items):page.items;
    cursor=page.next_cursor;
    $('#older').hidden=!cursor;
    if(!records.length){box.innerHTML=empty('还没有记录','','','shield');return;}
    box.innerHTML=table(['时间','组织','操作','对象','说明'],records.map(r=>`<tr><td>${esc(stamp(r.timestamp))}</td><td>${esc(r.organisation)}</td>
      <td><code>${esc(r.action)}</code></td><td>${esc(r.object)}</td><td>${esc(r.detail)}</td></tr>`).join(''));
  }

  const all=()=>Promise.all([loadHealth(),loadOrganisations(),loadAudit()]);
  $('#refresh').onclick=e=>task(e.currentTarget,null,all);
  $('#older').onclick=e=>task(e.currentTarget,null,()=>loadAudit(true));
  await all();
}
