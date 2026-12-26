import { session, $, $$, api, ico, esc, num, bytes, stamp, ago, pageHead, empty, table, busy, toast, dialog, confirmAction,
  onForm, alertBox, task, info, loadError, pairList, pages, actionName, objectName, detailText, copyText } from './ui.js';

const statusNames={active:'正常',suspended:'已暂停',closing:'注销中',closed:'已删除'};
const subscriptionNames={free:'免费',active:'生效中',trialing:'试用中',past_due:'扣款失败',unpaid:'未付款',paused:'已暂停',canceled:'已取消',incomplete:'等待付款',incomplete_expired:'付款未完成'};
const limit=(used,max,format)=>format(used)+(max?' / '+format(max):'');

// What needs the operator's attention, worst first.
function problems(h){
  const out=[];
  if(!h.writer_lease_ok)out.push('写入租约已失效，本实例不应继续写入。');
  if(h.unknown_proxy)out.push(`请求经过代理 ${h.unknown_proxy}，但它不在 trusted_proxies 中。所有访客会被当成同一个来源，共用登录和密钥限速。请把代理所在网段加入配置并重启。`);
  if(h.disk&&h.disk.available_bytes/h.disk.total_bytes<.15)out.push(`数据盘只剩 ${bytes(h.disk.available_bytes)}。`);
  if(h.archive&&!h.archive_ok)out.push('对象存储连接异常。');
  if(h.upload_failures)out.push(`启动以来归档上传失败 ${num(h.upload_failures)} 次。`);
  if(h.mirrored&&!h.mirror_ok)out.push('WAL 副本不可用。');
  if(h.wal_segments>100)out.push(`WAL 积压 ${num(h.wal_segments)} 段。`);
  // A single failed round is retried within seconds.
  if(h.maintenance_failing_since&&Date.now()-Date.parse(h.maintenance_failing_since)>5*60e3)out.push(`后台维护从 ${stamp(h.maintenance_failing_since)} 起一直失败，归档、备份和清理可能已停止：${h.maintenance_error}`);
  const lost=(h.troubled_files||[]).filter(f=>f.lost).length;
  if(h.files_set_aside)out.push(`${num(h.files_set_aside)} 个数据文件处理失败，系统会自动重试，其他文件不受影响。${lost?'标为“已丢失”的文件从未归档，本机也读不出来，目录备份中不包含它们。':'涉及的删除或合并会等到文件恢复后完成。'}`);
  if(h.failed_alert_deliveries)out.push(`过去 24 小时有 ${num(h.failed_alert_deliveries)} 条告警通知投递失败。`);
  if(h.overdue_purges)out.push(`${num(h.overdue_purges)} 个组织的数据删除逾期超过 1 小时，请查看服务日志。`);
  if(h.missing_subscriptions)out.push(`${num(h.missing_subscriptions)} 个组织的订阅在 Stripe 中找不到，满 7 天后会改为免费套餐。请检查 Stripe 密钥是否属于正确的账号和模式。`);
  if(h.unknown_prices?.length)out.push(`有订阅使用了未配置的 Stripe 价格：${h.unknown_prices.join('、')}。这些组织暂按已知的套餐处理，无法判断时按免费套餐限制。请把价格 ID 加入 stripe.old_prices 并重启。`);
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
  ])+(h.troubled_files?.length?`<h4>处理失败的数据文件</h4>`+table(['组织','文件段','开始时间','下次重试','状态'],h.troubled_files.map(f=>`<tr>
    <td class="mono">${esc(f.tenant_id)}</td><td class="mono">${esc(f.segment)}</td><td>${esc(stamp(f.since))}</td><td>${esc(stamp(f.retry_at))}</td>
    <td><span class="badge badge--${f.lost?'danger">已丢失':'warning">等待重试'}</span></td></tr>`).join('')):'');
}

export async function mount(root) {
  root.innerHTML=pageHead('平台运营','本实例的组织、用量和运行状态。这里看不到其他组织的日志内容。',
    '<button class="btn btn--secondary" id="refresh">刷新</button>')+
    `<section class="panel"><div class="panel__head"><h2>运行状态</h2></div><div class="panel__body" id="health">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>组织</h2><p>本月用量按自然月（UTC）计算。</p></div></div>
     <form class="log-toolbar" id="find-organisation"><div class="log-toolbar__row"><div class="search-box">${ico('search')}<input type="search" class="input" name="q" aria-label="搜索组织" placeholder="按名称、组织 ID 或所有者邮箱搜索"></div>
     <button type="submit" class="btn btn--primary">搜索</button></div>${alertBox}</form><div id="organisations">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>公告</h2><p>在所有客户的控制台顶部显示，也可以发邮件给组织所有者。</p></div><button type="button" class="btn btn--secondary btn--sm" id="announce">发布公告</button></div><div id="announcement-list">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>账号</h2><p>封禁后立即退出登录，也不能再登录。只列出通过单点登录进入的账号。</p></div></div>
     <form class="log-toolbar" id="find-account"><div class="log-toolbar__row"><div class="search-box">${ico('search')}<input type="search" class="input" name="q" aria-label="搜索账号" placeholder="按邮箱或账号 ID 搜索"></div>
     <button type="submit" class="btn btn--primary">搜索</button></div>${alertBox}</form><div id="accounts">${busy()}</div></section>
     <section class="panel"><div class="panel__head"><div><h2>平台审计</h2><p>运营账号做过的操作和系统执行的删除。日志检索记录在<a class="setup-link" href="/console/compliance.html#audit">合规与审计</a>。</p></div></div><div id="platform-audit">${busy()}</div>
     <div class="panel__body"><button type="button" class="btn btn--secondary btn--sm" id="older" hidden>更早的记录</button></div></section>`;

  async function loadHealth(){
    const box=$('#health');
    try{box.innerHTML=health(await api('platform/health'));}
    catch(err){loadError(box,err,loadHealth);}
  }

  let wanted='';
  const loadOrganisations=pages($('#organisations'),async cursor=>{
    const {items,next_cursor}=await api('platform/organizations?limit=20&q='+encodeURIComponent(wanted)+'&cursor='+encodeURIComponent(cursor));
    const html=items.length?table(['组织','状态与套餐','本月写入','本月查询','已存储','最近写入','操作'],items.map((o,i)=>{
      const open=o.status==='active'||o.status==='suspended';
      const plan=o.plan?`${o.plan} · ${subscriptionNames[o.subscription_status]||o.subscription_status}`:'手工管理';
      return `<tr data-row="${i}">
        <td><strong>${esc(o.name)}</strong><br><span class="cell-sub mono">${esc(o.id)}</span><br><span class="muted">${esc(o.owners||'没有所有者')} · ${num(o.members)} 人</span></td>
        <td>${esc(statusNames[o.status]||o.status)}${o.purge_after?`<br><span class="muted">${esc(stamp(o.purge_after))} 删除</span>`:''}<br><span class="muted">${esc(plan)}${o.writes_paused?' · 已停止写入':''}</span></td>
        <td>${esc(limit(o.month_bytes,o.quota.bytes_monthly,bytes))}<br><span class="muted">${num(o.month_events)} 条</span></td>
        <td>${esc(limit(o.month_queries,o.quota.queries_monthly,num))}</td>
        <td>${bytes(o.stored_bytes)}<br><span class="muted">${num(o.files)} 个文件</span></td>
        <td>${o.last_ingest?esc(ago(o.last_ingest)):'—'}</td>
        <td><div class="actions-row">${open&&!o.plan?'<button type="button" class="btn btn--secondary btn--sm" data-act="quota">额度</button>':''}
          ${open&&o.plan?'<span class="muted">额度随套餐</span>':''}
          ${open&&o.id!=='tenant_default'?`<button type="button" class="btn btn--${o.status==='active'?'danger':'secondary'} btn--sm" data-act="status">${o.status==='active'?'暂停':'恢复'}</button>`:''}
          ${o.status==='active'?'<button type="button" class="btn btn--link" data-act="owner">指定所有者</button>':''}</div></td></tr>`;
    }).join('')):empty(wanted?'没有找到组织':'还没有组织',wanted?'请检查名称或邮箱，或换一部分关键词。':'','',wanted?'search':'lock');
    return {html,next_cursor,bind:box=>$$('[data-act]',box).forEach(button=>button.onclick=()=>{
      const o=items[button.closest('[data-row]').dataset.row];
      if(button.dataset.act==='quota')editQuota(o);
      else if(button.dataset.act==='owner')assignOwner(o);
      else setStatus(button,o);
    })};
  });
  onForm($('#find-organisation'),async data=>{wanted=data.q.trim();await loadOrganisations(true);});

  // For an organisation whose owners can no longer sign in.
  function assignOwner(o){
    const d=dialog({title:'指定新的所有者',desc:'组织：'+o.name,body:`<form autocomplete="off">
      <p class="muted">仅用于所有者无法登录的情况：现有所有者 30 天内登录过时不能指定。请先核实对方的身份。</p>
      <p class="muted">对方已是成员时立即成为所有者，否则会收到邀请。现有所有者会收到邮件，邮箱和原因记入该组织的审计。</p>
      <label class="field">邮箱<input class="input" type="email" name="email" maxlength="254" required></label>
      <label class="field">原因（该组织能看到）<input class="input" name="reason" maxlength="100" required></label>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--primary" type="submit">指定所有者</button></div></form>`});
    onForm($('form',d),async data=>{
      const out=await api('platform/organizations/'+encodeURIComponent(o.id)+'/owner','POST',{email:data.email.trim(),reason:data.reason.trim()});
      d.finish();
      await Promise.all([loadOrganisations(),loadAudit()]);
      if(out.promoted){toast('对方已成为所有者','success','重新登录后生效。');return;}
      const link=(session.public_url||location.origin)+out.path;
      const shown=dialog({title:out.email==='sent'?'邀请邮件已发出':'把链接发给对方',desc:'链接 7 天内有效，只显示这一次。对方须用受邀邮箱登录。',
        body:`<div class="secret-box"><span>${esc(link)}</span><button type="button" class="btn btn--secondary btn--sm">复制</button></div>`});
      $('.secret-box button',shown).onclick=e=>copyText(link,e.currentTarget);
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

  async function loadAnnouncements(){
    const box=$('#announcement-list');
    let state;
    try{state=await api('platform/announcements');}
    catch(err){loadError(box,err,loadAnnouncements);return;}
    $('#announce').onclick=()=>publish(state);
    const {items}=state;
    if(!items.length){box.innerHTML=empty('还没有公告','计划维护、价格调整或条款变更时，可以在这里通知所有客户。','','info');return;}
    const now=Date.now();
    box.innerHTML=table(['公告','时间','邮件','状态','操作'],items.map(n=>{
      const ended=Date.parse(n.ends_at)<=now, showing=!n.withdrawn&&!ended;
      return `<tr><td><strong>${esc(n.title)}</strong><span class="cell-sub announcement-text">${esc(n.text)}</span></td>
        <td>${esc(stamp(n.created_at))}<span class="cell-sub">到 ${esc(stamp(n.ends_at))}</span></td>
        <td>${n.mail?`已发送 ${num(n.mailed||0)} 封${n.gave_up?`<span class="cell-sub">${num(n.gave_up)} 封发送失败</span>`:''}`:'不发送'}</td>
        <td><span class="badge${showing?' badge--success':''}">${n.withdrawn?'已撤回':ended?'已结束':'显示中'}</span></td>
        <td>${showing?`<button type="button" class="btn btn--secondary btn--sm" data-withdraw="${esc(n.id)}">撤回</button>`:''}</td></tr>`;
    }).join(''));
    $$('[data-withdraw]',box).forEach(b=>b.onclick=async()=>{
      if(!await confirmAction('撤回这条公告？','控制台不再显示它，尚未发出的邮件也不再发送。已发出的邮件无法收回。','撤回'))return;
      await task(b,null,async()=>{await api('platform/announcements/'+b.dataset.withdraw,'DELETE',{});toast('公告已撤回');await Promise.all([loadAnnouncements(),loadAudit()]);});
    });
  }
  function publish({recipients,mail_enabled:mail}){
    const d=dialog({title:'发布公告',desc:'所有登录用户都会在控制台看到，发布后不能修改，只能撤回。',body:`<form autocomplete="off">
      <label class="field">标题<input class="input" name="title" maxlength="60" required></label>
      <label class="field">内容<textarea class="input" name="text" rows="5" maxlength="1300" required></textarea></label>
      <label class="field">链接（可选，HTTPS）<input class="input" type="url" name="url" pattern="https://.+" placeholder="https://"></label>
      <label class="field">显示天数<input class="input" type="number" name="days" min="1" max="90" value="14" required></label>
      <label class="check-row"><input type="checkbox" name="mail" ${mail&&recipients?'':'disabled'}> ${mail?`同时发邮件给 ${num(recipients)} 位组织所有者`:'发送邮件（未配置邮件服务）'}</label>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--primary" type="submit">发布</button></div></form>`});
    onForm($('form',d),async data=>{
      await api('platform/announcements','POST',{title:data.title.trim(),text:data.text.trim(),url:data.url.trim(),days:Number(data.days),mail:!!data.mail});
      d.finish();toast('公告已发布','success',data.mail?'邮件会在几分钟内陆续发出。':'');
      await Promise.all([loadAnnouncements(),loadAudit()]);
    });
  }

  let search='';
  const loadAccounts=pages($('#accounts'),async cursor=>{
    const {items,next_cursor}=await api('platform/accounts?q='+encodeURIComponent(search)+'&cursor='+encodeURIComponent(cursor));
    return {html:items.length?table(['账号','组织','最近登录','状态','操作'],items.map((p,i)=>`<tr>
      <td><strong>${esc(p.email||'没有邮箱')}</strong><br><span class="cell-sub mono">${esc(p.subject)}</span></td>
      <td>${esc(p.organisations||'—')}</td><td>${p.last_login_at?esc(ago(p.last_login_at)):'—'}</td>
      <td>${p.banned_at?`<span class="badge badge--danger">已封禁</span><span class="cell-sub">${esc(stamp(p.banned_at))}${p.reason?' · '+esc(p.reason):''}</span>`:'<span class="badge badge--success">正常</span>'}${p.terms_version?`<br><span class="cell-sub">${esc(stamp(p.terms_accepted_at))} 同意条款 ${esc(p.terms_version)}</span>`:''}</td>
      <td><button type="button" class="btn btn--${p.banned_at?'secondary':'danger'} btn--sm" data-ban="${i}">${p.banned_at?'解除封禁':'封禁'}</button></td></tr>`).join('')):
      empty(search?'没有找到账号':'还没有账号',search?'请检查邮箱，或换一部分关键词。':'','','search'),next_cursor,
      bind:target=>$$('[data-ban]',target).forEach(b=>b.onclick=()=>{
        const p=items[Number(b.dataset.ban)];
        if(p.banned_at)lift(b,p);else ban(p);
      })};
  });
  onForm($('#find-account'),async data=>{search=data.q.trim();await loadAccounts(true);});

  function ban(p){
    const d=dialog({title:'封禁这个账号？',desc:p.email||p.subject,body:`<form autocomplete="off">
      <p class="muted">对方会立即退出所有组织，发出的邀请失效，同一邮箱也不能再登录。</p>
      ${p.organisations?`<p class="muted">所在组织不受影响：${esc(p.organisations)}。组织里的密钥仍然有效；需要一并停用时，请暂停对应的组织。</p>`:''}
      <label class="field">原因（可选，只有运营方能看到）<input class="input" name="reason" maxlength="100"></label>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--danger" type="submit">封禁账号</button></div></form>`});
    onForm($('form',d),async data=>{
      await api('platform/accounts','PUT',{subject:p.subject,banned:true,reason:data.reason.trim()});
      d.finish();toast('账号已封禁');await Promise.all([loadAccounts(true),loadAudit()]);
    });
  }
  async function lift(button,p){
    if(!await confirmAction('解除封禁？',`「${p.email||p.subject}」可以重新登录，原来的组织和角色不变。`,'解除封禁',false))return;
    await task(button,null,async()=>{
      await api('platform/accounts','PUT',{subject:p.subject,banned:false,reason:''});
      toast('已解除封禁');await Promise.all([loadAccounts(true),loadAudit()]);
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
    box.innerHTML=table(['时间','组织','操作','对象','说明'],records.map(r=>`<tr><td class="nowrap">${esc(stamp(r.timestamp))}</td><td>${esc(r.organisation)}</td>
      <td class="nowrap">${esc(actionName(r.action))}</td><td>${esc(objectName(r))}</td><td>${esc(detailText(r.detail))}</td></tr>`).join(''));
  }

  const all=()=>Promise.all([loadHealth(),loadOrganisations(true),loadAnnouncements(),loadAccounts(true),loadAudit()]);
  $('#refresh').onclick=e=>task(e.currentTarget,null,all);
  $('#older').onclick=e=>task(e.currentTarget,null,()=>loadAudit(true));
  await all();
}
