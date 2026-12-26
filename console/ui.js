export const $ = (sel, root = document) => root.querySelector(sel);
export const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
export const ico = Cairn.icon;
export const esc = v => String(v ?? '').replace(/[&<>"']/g, c => ({ '&':'&amp;', '<':'&lt;', '>':'&gt;', '"':'&quot;', "'":'&#39;' }[c]));
export const shellQuote = s => "'"+s.replaceAll("'","'\\''")+"'";
export const num = n => Number(n).toLocaleString('zh-CN');
export const dollars = v => v > 0 && v < .01 ? '< $0.01' : '$' + v.toLocaleString('en-US', {minimumFractionDigits:2, maximumFractionDigits:2});
export const pad = n => String(n).padStart(2, '0');
export const session = {};
// The server decides what a role may do; the console only hides what it would refuse.
export const can = capability => Boolean(session.can?.includes(capability));
export const toast = (title, type = 'success', message = '') => Cairn.toast({title, type, message});
export const bytes = n => {
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  while (n >= 1000 && i < units.length - 1) { n /= 1000; i++; }
  return `${n.toFixed(!i || n >= 100 ? 0 : 1)} ${units[i]}`;
};
export function localTime(value, seconds = false) {
  if (!value) return '';
  const d = new Date(value);
  return `${d.getFullYear()}-${pad(d.getMonth()+1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}${seconds ? ':' + pad(d.getSeconds()) : ''}`;
}
export const stamp = v => v ? localTime(v, true).replace('T', ' ') : '—';
export const ago = v => {
  if (!v) return '尚未收到';
  const sec = Math.max(0, (Date.now() - new Date(v)) / 1000);
  return sec < 60 ? '刚刚' : sec < 3600 ? `${Math.floor(sec / 60)} 分钟前` : sec < 86400 ? `${Math.floor(sec / 3600)} 小时前` : stamp(v);
};
// What the audit log calls things. Some actions share a prefix with others.
export const actionNames={
  ai_query:'AI 查询',human_query:'人工 API 查询',console_query:'控制台查询',model_assist:'本地模型建议',
  login:'密码登录',login_code_refused:'动态验证码错误',oidc_login:'单点登录',logout:'退出',
  key_create:'创建密钥',key_rotate:'轮换密钥',key_revoke:'吊销密钥',key_limit:'修改密钥限额',
  source_create:'新建数据源',source_delete:'删除数据源',source_timezone:'修改数据源时区',
  parser_save:'保存解析规则',parser_activate:'启用解析规则',parser_deactivate:'停用解析规则',parser_rollback:'回退解析规则',parser_backtest:'测试解析规则',parser_delete:'删除解析规则',
  alert_rule_create:'新建告警规则',alert_rule_update:'修改告警规则',alert_rule_delete:'删除告警规则',alert_rule_test:'测试告警通知',
  alert_firing:'告警触发',alert_resolved:'告警恢复',alert_ok:'告警恢复',alert_delivery_succeeded:'告警通知成功',alert_delivery_failed:'告警通知失败',quota_soft_limit:'用量提醒',
  tenant_create:'创建组织',tenant_status_update:'修改组织状态',tenant_quota_update:'修改额度',
  tenant_invite:'邀请成员',tenant_invite_accept:'接受邀请',tenant_invite_decline:'拒绝邀请',tenant_invite_revoke:'撤销邀请',
  tenant_member_update:'修改成员角色',tenant_member_delete:'移除成员',tenant_member_leave:'成员退出',sessions_end:'退出其他设备',
  organisation_rename:'修改组织名称',organisation_export:'导出组织日志',organisation_close:'注销组织',organisation_restore:'撤销注销',organisation_purged:'组织数据已删除',
  account_deleted:'账号已注销',announcement_publish:'发布公告',announcement_withdraw:'撤回公告',tenant_owner_assign:'运营方指定所有者',account_ban:'封禁账号',account_unban:'解除封禁',
  billing_checkout:'打开付款页',subscription_update:'订阅变更',billing_price_update:'修改计费单价',storage_price:'修改存储单价',storage_test:'测试存储连接',
  retention_update:'修改留存策略',retention_expire:'清理过期日志',deletion_register:'登记删除请求',deletion_hide:'隐藏待删日志',deletion_complete:'完成删除',
  audit_export:'导出审计',mirror_recovery:'从 WAL 副本恢复',rebuild:'重建目录'
};
export const actionName=type=>actionNames[type]||type;
const systemActors={'':'系统',system:'系统',stripe:'Stripe',admin:'运营账号 admin',env_write:'配置中的写入密钥',env_ai_read:'配置中的查询密钥'};
export const actorName=row=>row.actor_name||systemActors[row.actor]||row.actor;
// Objects that are not an ID carry no information beyond the action.
const plainObjects=['session','csv','retention','files','wal','usage'];
export const objectName=row=>row.object_name||(plainObjects.includes(row.object)?'—':row.object);
const details={'Signed in':'已登录','Signed out':'已退出','OIDC sign-in':'通过单点登录','Data removed':'数据已删除',
  'Remove this user from the identity provider':'请在身份服务中删除这个用户',suspended:'已暂停',active:'已恢复','quota updated':'额度已更新',
  Revoked:'已吊销','Source removed':'数据源已删除','Account deleted':'账号已注销','Hidden from new queries':'新的查询不再显示','Not known to Stripe':'支付服务中找不到订阅，已改为免费套餐'};
export const detailText=text=>details[text]||text;
export const roleName = role => ({owner:'所有者',admin:'管理员',operator:'操作员'})[role] || '只读用户';
export const pageHead = (title, desc, actions = '') => `<div class="page-head"><div><h1>${esc(title)}</h1><p>${esc(desc)}</p></div><div class="page-head__actions">${actions}</div></div>`;
export const busy = () => '<div class="loading" role="status" aria-label="正在加载"><div class="skeleton"></div><div class="skeleton"></div><div class="skeleton"></div></div>';
export const empty = (title, note, action='', icon='database') => `<div class="empty"><span class="icon-box">${ico(icon)}</span><h3>${esc(title)}</h3><p>${esc(note)}</p>${action}</div>`;
export function table(heads,rows) {
  const t=document.createElement('template');
  t.innerHTML=`<div class="scroll-x" tabindex="0"><table class="data-table"><thead><tr>${heads.map(h=>`<th scope="col">${esc(h)}</th>`).join('')}</tr></thead><tbody>${rows}</tbody></table></div>`;
  if(heads.length>2){
    $('table',t.content).classList.add('stack-small');
    for(const row of $$('tbody tr',t.content)){
      [...row.cells].forEach((cell,i)=>{cell.dataset.label=heads[i];});
    }
  }
  return t.innerHTML;
}
// A person can belong to two organisations of one name; only then is part of the ID shown.
export const orgNames = items => new Map(items.map(o=>[o.id,items.some(x=>x.id!==o.id&&x.name===o.name)?`${o.name} · ${o.id.slice(-6)}`:o.name]));
export const options = (entries, chosen) => entries.map(entry => {
  const [key, text] = Array.isArray(entry) ? entry : [entry,entry];
  return `<option value="${esc(key)}" ${key===chosen?'selected':''}>${esc(text)}</option>`;
}).join('');
export const metric = (icon, label, value, note) => `<section class="panel metric"><h2 class="metric__label">${ico(icon)}${esc(label)}</h2><div class="metric__value">${value}</div><div class="metric__note">${note}</div></section>`;
export const status = s => {
  const [kind,text] = ({ok:['ok','正常'],warning:['bad','解析异常'],silent:['warn','静默']})[s] || ['warn',s];
  return `<span class="status status--${kind}">${esc(text)}</span>`;
};
const messages = {
  INVALID_NAME:'请填写名称。名称不能只有空格，也不能太长。',
  LOGIN_REQUIRED:'登录已过期，请重新登录。',
  SOURCE_CHANGED:'数据源设置已更改，请刷新后再试。', KEY_ACTIVE:'该数据源已有有效密钥，请到密钥页轮换。',
  MODEL_UNAVAILABLE:'本地模型服务不可用，请检查配置或使用内置规则。', MODEL_OUTPUT:'模型未能生成有效建议，请修改描述或使用内置规则。', KEY_CHANGED:'该密钥或限额已更新，请刷新后重试。', NETWORK:'连接失败，请检查地址与网络。', CSRF:'会话验证失败，请刷新页面重试。', INVALID_LOGIN:'登录信息不正确。', ALERT_SCOPE_LIMIT:'每个组织最多 10 条限定服务或关键词的规则，请先删除不用的规则。', ALERT_LIMIT:'每个组织最多 50 条告警规则，请先删除不用的规则。', PARSER_LIMIT:'每个组织最多 100 条解析规则，请先删除不用的规则。', SOURCE_LIMIT:'每个组织最多 200 个数据源，请先删除不用的数据源。', KEY_LIMIT:'每个组织最多 500 个有效密钥（含宽限期内的旧密钥），请先吊销不用的密钥。', INVITE_REQUIRED:'请按邮箱邀请，对方接受后才会加入。', EXPORT_RUNNING:'本组织正在导出，请等它完成。', EXPORT_ACCOUNT:'你正在导出另一个组织，请等它完成。', DOWNLOAD_RUNNING:'本组织正在下载另一份检索结果，请稍后再试。', TERMS_CHANGED:'条款已有新版本，请刷新页面。', EXPORT_BUSY:'现在导出的人较多，请几分钟后再试。', LAST_OWNER:'组织必须保留一位所有者。请先把另一位成员设为所有者，或注销组织。', TENANT_SUSPENDED:'这个组织已被运营方暂停使用，请联系运营方。', QUOTA_QUERIES:'本月查询次数已用完，下月 1 日（UTC）恢复。要继续查询，请到套餐页升级或联系管理员。', QUOTA_EVENTS:'本月写入条数已达上限。', QUOTA_BYTES:'本月写入量已达上限。', FORBIDDEN:'当前账号没有此权限。',
  SCAN_BUDGET_EXCEEDED:'查询超出预算，请缩小时间范围或指定服务。', BUSY:'查询繁忙，请稍后重试。', MAINTENANCE_BUSY:'存储正在处理其他任务，请稍后重试。',
  RATE_LIMIT:'请求过于频繁，请稍后重试。', TIMEOUT:'查询超时，请缩小范围。', ESTIMATE_CHANGED:'影响范围已变更，请重新预估。',
  NO_SAMPLES:'找不到可回测的日志，请先向绑定的服务或数据源写入样本。', ALREADY_EXISTS:'名称已使用，请换一个名称。', NOT_FOUND:'找不到该记录，请刷新列表。',
  ACCESS_DENIED:'存储拒绝访问，请检查凭证和权限。', NO_SUCH_BUCKET:'找不到存储桶，请检查桶名和区域。', CLOCK_SKEW:'服务器时钟与存储服务不同步。',
  DISK:'本地写入失败，请检查数据目录和 WAL 副本目录的权限及剩余空间。', OBJECT_MISSING:'归档对象缺失，请检查存储前缀并从备份恢复。',
  SIGNUP_CLOSED:'本实例没有开放创建组织，请索取邀请。', ORGANISATION_LIMIT:'你拥有的组织数已达上限。', EMAIL_UNVERIFIED:'需要已验证的邮箱。',
  OWNER_ACTIVE:'有所有者在 30 天内登录过，请由他们自己调整成员。如果账号被盗，请先封禁该账号。', EMAIL_BANNED:'这个邮箱已被封禁，请指定其他人。', ALREADY_OWNER:'对方已经是所有者。', TENANT_INACTIVE:'组织不在正常状态，请先恢复它。', SIGNUP_DISABLED:'本实例没有开启邀请，只能指定已有成员。',
  INVITATION_INVALID:'邀请已失效，请索取新的邀请。', INVITATION_EMAIL:'这个邀请发给了另一个邮箱，请用受邀邮箱登录。',
  PLAN_REQUIRED:'当前套餐不支持此操作或已达上限，请到套餐页查看。', PAYMENT_OVERDUE:'付款逾期，写入已暂停。请到套餐页更新付款方式。',
  PAYMENTS_DISABLED:'本实例没有启用在线支付，请联系运营方。', NOT_ON_A_PLAN:'这个组织由运营方直接管理。', PLAN_MANAGED:'这个组织的限额由套餐决定。',
  ALREADY_SUBSCRIBED:'已有订阅，请在账单管理里变更。', NO_CUSTOMER:'还没有购买记录，请先选择套餐。', BILLING_RESET:'支付服务中找不到原来的付款资料，请重新选择套餐。', NO_EMAIL:'你的账号没有邮箱，无法接收测试邮件。', ALERT_TEST_LIMIT:'今天的测试次数已用完，请明天再试。', CHECKOUT_BUSY:'正在打开付款页，请稍后重试。', PAYMENT_PROVIDER:'支付服务暂时没有响应，请稍后重试。',
  ORGANISATION_CLOSED:'这个组织正在注销或已经删除。所有者可以在宽限期内撤销。', NOT_CLOSABLE:'运营方自己的组织不能注销。',
  BINDING_IN_USE:'该范围已有启用的规则，请先停用原规则。', TIME_RANGE_REQUIRED:'请选择有效的时间范围。', INTERNAL:'操作未完成，请查看服务日志。'
};
// How to reach whoever runs this instance, as text for errors and as a link.
export const contactText=()=>session.contact?.replace(/^mailto:/,'')||'';
export const contactLink=(text='联系运营方')=>session.contact?`<a href="${esc(session.contact)}" ${session.contact.startsWith('mailto:')?'':'target="_blank" rel="noopener"'}>${esc(text)}</a>`:esc(text);
export async function api(path, method='GET', body, signal) {
  const headers = {Accept:'application/json'};
  if (method !== 'GET') {
    headers['Content-Type']='application/json';
    if (session.csrf) headers['X-Cairn-CSRF']=session.csrf;
  }
  const control = new AbortController();
  const abort = () => control.abort();
  if (signal?.aborted) abort();
  signal?.addEventListener('abort', abort, {once:true});
  const timer = setTimeout(abort, path==='logs/download' ? 300000 : 30000);
  let response, data;
  try {
    response = await fetch('/api/v1/'+path, {method, headers, signal:control.signal, credentials:'same-origin', cache:'no-store', body:body===undefined ? undefined : JSON.stringify(body)});
    if (response.ok && /^(application\/x-ndjson|text\/csv)/.test(response.headers.get('Content-Type'))) return await response.blob();
    data = await response.json();
  } catch (err) {
    if (signal?.aborted) throw err;
    const uncertain=method!=='GET'&&path!=='login'&&!path.includes('dry_run=true')&&!path.includes('/reparse')&&
      !['logs/search','logs/download','parsers/detect','parsers/preview','assist/filters','assist/parser'].includes(path);
    throw Object.assign(new Error(messages.NETWORK+(uncertain?' 请求可能已经生效，请先核对当前状态再重试。':'')),{code:'NETWORK',uncertain});
  } finally { clearTimeout(timer); signal?.removeEventListener('abort',abort); }
  if (!response.ok) {
    if (response.status===401 && session.csrf && path!=='login') expired();
    // Suspended while in use: the start page explains it and what is still possible.
    if (data.code==='TENANT_SUSPENDED' && session.organisation_status==='active') location.replace('/console/');
    const msg=messages[data.code] || [data.message,data.hint].filter(Boolean).join(' ');
    const retry=response.headers.get('Retry-After');
    let description=retry&&data.code==='RATE_LIMIT' ? `请求过于频繁，请在 ${retry} 秒后重试。` : data.code==='SCAN_BUDGET_EXCEEDED' ? msg+' '+data.message : msg;
    if(description&&contactText())description=description.replace('联系运营方',`联系运营方（${contactText()}）`);
    throw Object.assign(new Error(description || '请求失败'), {code:data.code,status:response.status});
  }
  return data;
}
export function showError(target, err) {
  if (!target) { toast('操作未完成','error',err.message); return; }
  target.hidden=false;
  target.textContent=err.message;
}
export async function task(button, target, action) {
  if (button?.disabled) return;
  if (button) {button.disabled=true;button.setAttribute('aria-busy','true');}
  if (target) {target.hidden=true;target.textContent='';}
  try {return await action();}
  catch(err) {
    if(err.name==='AbortError')return;
    showError(target,err);
    // Let the user review the form and submit the current values. Do not
    // automatically replay a write whose response might have been lost.
    if(target&&button&&err.code==='NETWORK'&&!err.uncertain){
      const retry=document.createElement('button');
      retry.className='btn btn--link btn--sm';retry.type='button';retry.textContent='重试';
      retry.onclick=()=>{button.focus();button.click();};
      target.append(' ',retry);
    }
  }
  finally {if(button){button.disabled=false;button.removeAttribute('aria-busy');}}
}
export function onForm(form, action) {
  form.addEventListener('submit', e => {
    e.preventDefault();
    const values=Object.fromEntries(new FormData(form));
    task(e.submitter || $('[type=submit]',form), $('[role=alert]',form), () => action(values,e.submitter));
  });
}
export const alertBox = '<p class="error-note" role="alert" hidden></p>';
export function loadError(root, error, retry) {
  root.innerHTML=`<div class="panel"><div class="empty" role="alert">${ico('alert')}<p>${esc(error.message)}</p><button class="btn btn--secondary">重试</button></div></div>`;
  $('button',root).onclick=retry;
}

let serial=0;
export function dialog({title,desc='',body='',foot='',wide=false,locked=false,drawer=false}) {
  const d=document.createElement('dialog');
  d.id='dialog-'+(++serial);
  d.className='modal'+(drawer?' side-dialog':'');
  d.setAttribute('aria-labelledby',d.id+'-title');
  d.innerHTML=`<div class="modal__panel${wide?' modal__panel--wide':''}">
    <div class="modal__head"><div><h3 id="${d.id}-title">${esc(title)}</h3>${desc?`<p>${esc(desc)}</p>`:''}</div>
    <button type="button" class="icon-btn" aria-label="关闭" data-close ${locked?'hidden':''}>${ico('x')}</button></div>
    <div class="dialog-content">${body}</div><div class="modal__foot" ${foot?'':'hidden'}>${foot}</div></div>`;
  const trigger=document.activeElement;
  d.locked=locked;
  d.finish=value=>{
    if(!d.open)return;
    d.close(value || '');
    d.remove();
    if(trigger?.isConnected)trigger.focus({preventScroll:true});
  };
  d.addEventListener('cancel',e=>{e.preventDefault(); if(!d.locked)d.finish();});
  d.addEventListener('click',e=>{
    if (e.target===d) e.stopPropagation();
    if (!d.locked && (e.target===d || e.target.closest('[data-close]'))) d.finish();
  });
  document.body.append(d);
  Cairn.modal.open(d.id);
  return d;
}
// The session ended while the page was in use. The page stays, with whatever was
// typed into it, and goes on once the same person has signed in in another tab.
let waiting;
function expired(){
  if(waiting)return;
  const d=waiting=dialog({title:'登录已过期',locked:true,
    body:`<p class="muted">请在新标签页重新登录，再回到这里。本页没保存的内容还在。</p>${alertBox}`,
    foot:`<button type="button" class="btn btn--ghost" data-reload>放弃并刷新</button><button type="button" class="btn btn--secondary" data-resume>我已登录</button>
    <a class="btn btn--primary" target="_blank" rel="noopener" href="/console/${session.email?'?org='+encodeURIComponent(session.tenant_id):session.platform_admin?'?operator':''}">重新登录</a>`});
  const resume=async()=>{
    const response=await fetch('/api/v1/session',{credentials:'same-origin',cache:'no-store'});
    if(!response.ok)return false;
    const now=await response.json();
    if(['email','role','tenant_id','platform_admin'].some(k=>now[k]!==session[k])){location.reload();return true;}
    Object.assign(session,now);
    waiting=null;window.removeEventListener('focus',quiet);
    d.finish();toast('已重新登录，请再做一次刚才的操作');
    return true;
  };
  const quiet=()=>resume().catch(()=>{});
  window.addEventListener('focus',quiet);
  $('[data-reload]',d).onclick=()=>location.reload();
  $('[data-resume]',d).onclick=e=>task(e.currentTarget,$('[role=alert]',d),async()=>{
    if(!await resume())throw new Error('还没有登录。请先在新标签页完成登录。');
  });
}
export function confirmAction(title, text, verb, danger=true) {
  return new Promise(resolve=>{
    const d=dialog({title,body:`<p class="muted">${esc(text)}</p>`,foot:`<button class="btn btn--ghost" data-close autofocus>取消</button><button class="btn btn--${danger?'danger':'primary'}" data-confirm>${esc(verb)}</button>`});
    d.onclose=()=>resolve(d.returnValue==='yes');
    $('[data-confirm]',d).onclick=()=>d.finish('yes');
  });
}
const copyFeedback=new WeakMap();
export function resetCopy(button){
  const current=copyFeedback.get(button);
  if(!current)return;
  clearTimeout(current.timer);
  button.innerHTML=current.label;
  copyFeedback.delete(button);
}
export async function copyText(text, button) {
  resetCopy(button);
  const feedback={label:button.innerHTML};
  copyFeedback.set(button,feedback);
  let copied=false;
  try { await navigator.clipboard.writeText(text); copied=true; } catch {
    const area=document.createElement('textarea');
    area.className='sr-only';area.value=text;
    (button.closest('dialog') || document.body).append(area);area.select();
    try {copied=document.execCommand('copy');} catch {}
    area.remove();
  }
  if(copyFeedback.get(button)!==feedback)return;
  button.textContent=copied?'已复制':'请手动复制';
  feedback.timer=setTimeout(()=>resetCopy(button),1700);
  if(copied&&!button.closest('dialog'))toast('已复制到剪贴板');
}
export function revealKey(secret,title='请保存密钥') {
  const d=dialog({title,locked:true,wide:true,
    desc:'完整密钥只显示这一次。请保存到密码管理器，关闭后无法找回。',
    body:`<div class="secret-box"><span>${esc(secret)}</span><button class="btn btn--secondary btn--sm" data-copy>复制</button></div>
    <label class="check-row"><input type="checkbox">我已将密钥保存到安全的位置</label>`,
    foot:'<button class="btn btn--primary" disabled>完成</button>'});
  const done=$('.modal__foot button',d);
  $('[data-copy]',d).onclick=e=>copyText(secret,e.currentTarget);
  $('input',d).onchange=e=>{done.disabled=!e.target.checked;};
  done.onclick=()=>{if($('input',d).checked)d.finish();};
}
export function pager(container, current, next, onPage) {
  if (!current&&!next) return;
  const nav=document.createElement('div');nav.className='pager';
  nav.innerHTML=`<button class="btn btn--secondary btn--sm" ${current?'':'disabled'}>上一页</button><button class="btn btn--secondary btn--sm" ${next?'':'disabled'}>下一页</button>`;
  nav.firstElementChild.onclick=()=>onPage(-1);
  nav.lastElementChild.onclick=()=>onPage(1,next);
  container.append(nav);
}
export function plot(container, series, key, fmt, daily=false) {
  const peak=Math.max(0,...series.map(p=>p[key]));
  const ceiling=Math.max(1,peak);
  const W=650, H=205, left=Math.max(76,fmt(ceiling).length*10+12), top=16, bottom=32, right=18, span=H-top-bottom;
  const x=i=>left+(W-left-right)*i/(series.length-1);
  const y=p=>top+(ceiling-p[key])*span/ceiling;
  const path=series.map((p,i)=>`${i?'L':'M'}${x(i).toFixed(2)} ${y(p).toFixed(2)}`).join(' ');
  // The server's rolling windows include the current minute. Label each
  // point with its last included minute, even across a local date change.
  const label=p=>localTime(new Date(p.start).getTime()+((daily?1440:60)-1)*60000).replace('T',' ').slice(5);
  const ticks=(ceiling===1?[0,1]:[0,0.5,1]).map(n=>`<line class="grid-line" x1="${left}" x2="${W-right}" y1="${top+n*span}" y2="${top+n*span}"/><text class="axis-text" x="${left-10}" y="${top+n*span+4}" text-anchor="end">${esc(fmt((1-n)*ceiling))}</text>`).join('');
  const labels=[0,.25,.5,.75,1].map(n=>{
    const i=Math.round(n*(series.length-1));
    return `<text class="axis-text" x="${x(i)}" y="${H-6}" text-anchor="${n===0?'start':n===1?'end':'middle'}">${esc(daily?label(series[i]).slice(0,5):label(series[i]).slice(-5))}</text>`;
  }).join('');
  const grad='chart-'+(++serial);
  container.innerHTML=`<div class="chart-wrap"><svg viewBox="0 0 ${W} ${H}" class="chart" tabindex="0" role="img" aria-label="趋势图，最高 ${esc(fmt(peak))}，使用左右方向键查看数值">
    <defs><linearGradient id="${grad}" x1="0" x2="0" y1="0" y2="1"><stop stop-color="var(--accent)" stop-opacity=".22"/><stop offset="1" stop-color="var(--accent)" stop-opacity="0"/></linearGradient></defs>
    ${ticks}<path fill="url(#${grad})" d="${path} L${W-right} ${H-bottom} L${left} ${H-bottom}Z"/><path class="line" d="${path}"/>${labels}
    <circle class="dot-hover" r="4.5" cx="${x(series.length-1)}" cy="${y(series.at(-1))}"/></svg><div class="chart-tip" role="status"></div></div>`;
  const svg=$('svg',container),dot=$('circle',svg),tip=$('.chart-tip',container);
  let current=series.length-1;
  const focus=i=>{
    current=Math.max(0,Math.min(series.length-1,i));
    const p=series[current];
    dot.setAttribute('cx',x(current));dot.setAttribute('cy',y(p));
    tip.textContent='截至 '+label(p)+' · '+fmt(p[key]);
    const inset=Math.min(50, 50*tip.offsetWidth/Math.max(1,svg.clientWidth));
    tip.style.left=Math.min(100-inset,Math.max(inset,x(current)*100/W))+'%';
    tip.style.top=y(p)*100/H+'%';tip.classList.add('is-on');
  };
  svg.onpointermove=e=>{
    const rect=svg.getBoundingClientRect();
    focus(Math.round(((e.clientX-rect.left)*W/rect.width-left)*(series.length-1)/(W-left-right)));
  };
  svg.onkeydown=e=>{if(e.key==='ArrowLeft'||e.key==='ArrowRight'){e.preventDefault();focus(current+(e.key==='ArrowLeft'?-1:1));}};
  svg.onfocus=()=>focus(current);
  svg.onblur=svg.onpointerleave=()=>tip.classList.remove('is-on');
}

// Keep a modal on screen while a newly issued credential is in flight.
export function lock(d, locked=true) {
  d.locked=locked;
  $$('[data-close]',d).forEach(b=>b.hidden=locked);
}
export const info = (html,warn=false) => `<div class="callout${warn?' callout--warn':''}">${ico(warn?'alert':'info')}<div>${html}</div></div>`;
export const pairList = entries => `<dl class="kv">${entries.map(([label,value])=>`<dt>${esc(label)}</dt><dd>${esc(value??'—')}</dd>`).join('')}</dl>`;
export function codeBlock(label, text, copy=true) {
  return `<div class="code"><div class="code__bar"><span>${esc(label)}</span>${copy?`<button class="btn btn--sm copy-code" type="button">${ico('copy')}复制</button>`:''}</div><pre tabindex="0" role="group" aria-label="${esc(label||'代码')}"><code>${esc(text)}</code></pre></div>`;
}
export function saveFile(blob,name){
  const link=document.createElement('a');
  link.href=URL.createObjectURL(blob);link.download=name;
  document.body.append(link);link.click();link.remove();
  setTimeout(()=>URL.revokeObjectURL(link.href),5000);
}
export function bindCopy(root){
  $$('.copy-code',root).forEach(button=>{
    button.onclick=()=>copyText($('code',button.closest('.code')).textContent,button);
  });
}
export function pages(container,render) {
  const history=[''];
  let generation=0;
  const load=async(reset=false)=>{
    if(reset)history.splice(1);
    const id=++generation, cursor=history.at(-1);
    try {
      const result=await render(cursor);
      if(id!==generation)return;
      container.innerHTML=result.html;
      result.bind?.(container);
      pager(container,cursor,result.next_cursor,(step,next)=>{
        if(step>0)history.push(next);else history.pop();
        load();
      });
    } catch(err){
      if(id===generation)loadError(container,err,()=>load());
    }
  };
  return load;
}
export async function listAll(path) {
  const result=[];
  let cursor='';
  do {
    const data=await api(path+'?limit=100&cursor='+encodeURIComponent(cursor));
    result.push(...data.items);
    cursor=data.next_cursor;
  }while(cursor);
  return result;
}
