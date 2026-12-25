import { $, $$, api, session, can, esc, ico, dialog, roleName, info, task, onForm, alertBox, busy, loadError, options, orgNames, toast, contactLink } from './ui.js';
import { assistantSetup, bindAssistants } from './assistants.js';
import { onboarding, suspended, account } from './onboarding.js';

const root=$('#root');
const requestedPage=location.pathname.split('/').pop().replace(/\.html$/,'') || 'index';
// id, icon, title, capability needed to open the page
const navigation=[
  ['index','layers','概览','read'],['sources','database','数据源','ingest_config'],['logs','search','日志','read'],
  ['keys','lock','密钥','ingest_config'],['parsers','filter','解析规则','ingest_config'],['alerts','alert','告警','ingest_config'],['storage','box','存储与留存','usage_read'],
  ['plan','bolt','套餐','usage_read'],['members','lock','成员','members'],['compliance','shield','合规与审计','data_policy'],['platform','shield','平台运营','platform']
];
const brand=`<a class="brand" href="/console/" aria-label="Cairn 控制台">
  <svg class="brand__mark" viewBox="0 0 32 32" aria-hidden="true"><rect x="3" y="20" width="26" height="9" rx="4.5" fill="currentColor" opacity=".9"/><rect x="7" y="11.5" width="18" height="7" rx="3.5" fill="currentColor" opacity=".6"/><rect x="11.5" y="4" width="9" height="6" rx="3" fill="var(--accent)"/></svg>
  Cairn<span class="brand__cn">控制台</span></a>`;
const theme=`<button class="icon-btn theme-toggle" type="button" data-theme-toggle aria-label="切换主题">${ico('sun','icon-sun')}${ico('moon','icon-moon')}</button>`;

// Why the identity provider's sign-in did not end in the console.
const ssoErrors={
  FORBIDDEN:'这个账号还没有访问权限。请联系管理员把你加入组织，并确认组织 ID。',
  OIDC_TENANT:'你的账号属于多个组织。请填写组织 ID 后重试。',
  TENANT_NOT_FOUND:'没有找到这个组织。请检查组织 ID。',
  TENANT_SUSPENDED:'这个组织已暂停使用。请联系管理员。',
  RATE_LIMIT:'尝试次数过多。请稍后再试。',
  ACCOUNT_BANNED:'这个账号已被封禁，不能登录。如有疑问，请联系运营方。',
  EMAIL_UNVERIFIED:'登录服务没有确认你的邮箱。请先完成邮箱验证。',
  SSO_LINKED:'新的登录方式已经并入你的账号。请再点一次登录。',
  SSO_USE_PROVIDER:'这个邮箱已经用 Google 或 Apple 注册。请用当时的按钮登录。'
};

function login(){
  const failed=new URLSearchParams(location.search).get('sso_error');
  if(failed)history.replaceState(null,'',location.pathname);
  document.title='登录 · Cairn 控制台';
  root.innerHTML=`<main class="login" id="main">
   <div class="login-top">${brand}${theme}</div>
   <div class="login-center">
    <div class="login-card panel">
     <div class="login-intro">
      <span class="login-symbol">${ico('lock')}</span>
      <h1>登录控制台</h1><p id="login-hint">正在读取登录方式…</p>
     </div>
     <p class="error-note" role="alert" id="sso-error" ${failed?'':'hidden'}>${failed?esc(ssoErrors[failed]||'单点登录没有完成，请重试。'):''}</p>
     <form class="flow" id="login" hidden>
      <label class="field">账号<input class="input" name="username" autocomplete="username" required value="admin" autocapitalize="none"></label>
      <label class="field">密码<input class="input" type="password" name="password" autocomplete="current-password" required placeholder="输入密码"></label>
      <label class="field" id="login-code" hidden>动态验证码<input class="input" name="code" autocomplete="one-time-code" inputmode="numeric" maxlength="7" placeholder="验证器应用中的 6 位数字"></label>
      ${alertBox}
      <button class="btn btn--primary" type="submit">登录 ${ico('arrow')}</button>
     </form>
     <form class="flow login-sso" id="sso" hidden>
      <label class="field">组织 ID（可选）<input class="input" name="tenant" autocomplete="organization" autocapitalize="none" maxlength="100"></label>
      ${alertBox}
      <button class="btn btn--secondary" type="submit">使用单点登录</button>
     </form>
     <div class="flow" id="providers" hidden></div>
     <p class="login-legal muted" id="legal" hidden></p>
     <p class="login-legal muted" id="contact" hidden></p>
     <details class="login-help" id="first-login" hidden><summary>首次登录</summary>
      <p>本机首次启动时，管理员密码保存在数据目录的 <code>admin.password</code> 文件中。若部署时已指定密码，请使用部署者提供的密码。需要动态验证码时，密钥在同一目录的 <code>admin.totp</code> 中，或由部署者提供。</p>
     </details>
    </div>
    <div class="instance mono">${ico('database')}${esc(location.host)}</div>
   </div>
  </main>`;
  onForm($('#login'),async data=>{
    Object.assign(session,await api('login','POST',data));
    $('#login').reset();
    await shell();
  });
  onForm($('#sso'),async data=>{
    const {authorization_url}=await api('login/oidc?tenant='+encodeURIComponent(data.tenant.trim()));
    keepPlace();
    location.assign(authorization_url);
  });
  const local=hint=>{
    $('#login').hidden=$('#first-login').hidden=false;
    $('#login-hint').textContent=hint;
    $('[name=password]').focus({preventScroll:true});
  };
  api('login/options').then(choices=>{
    if(!$('#sso'))return;
    session.contact=choices.contact;
    if(choices.contact){
      if(failed)$('#sso-error').innerHTML=esc($('#sso-error').textContent).replace('联系运营方',contactLink());
      $('#contact').hidden=false;
      $('#contact').innerHTML=`登录遇到问题？${contactLink()}`;
    }
    $('#login-code').hidden=!choices.admin_code;
    if(!choices.sso){local('使用此 Cairn 实例的本地账号。');return;}
    // Signing in is recorded as agreeing, so this shows for every kind of sign-on.
    if(choices.terms_url){
      $('#legal').hidden=false;
      $('#legal').innerHTML=`${choices.providers.length?'继续':'使用单点登录'}即表示你同意<a href="${esc(choices.terms_url)}" target="_blank" rel="noopener">服务条款</a>，并已阅读<a href="${esc(choices.privacy_url)}" target="_blank" rel="noopener">隐私政策</a>。`;
    }
    // Customers never see the operator's form; it has its own address.
    if(choices.providers.length&&new URLSearchParams(location.search).has('operator')){local('运营账号登录。');return;}
    if(!choices.providers.length){
      local('');
      $('#sso').hidden=false;
      $('#login-hint').textContent='使用本地账号，或组织的单点登录。';
      return;
    }
    const names={Google:'使用 Google 登录',SignInWithApple:'使用 Apple 登录',COGNITO:'使用邮箱验证码登录'};
    const box=$('#providers');
    box.hidden=false;
    box.innerHTML=choices.providers.map(p=>`<button type="button" class="btn btn--secondary" data-provider="${esc(p)}">${esc(names[p]||'使用 '+p+' 登录')}</button>`).join('')+alertBox;
    $$('[data-provider]',box).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',box),async()=>{
      const {authorization_url}=await api('login/oidc?provider='+encodeURIComponent(b.dataset.provider));
      keepPlace();
      location.assign(authorization_url);
    }));
    $('#login-hint').textContent=choices.signup==='open'?'登录或注册。':'使用受邀邮箱登录。';
  }).catch(()=>{if($('#login'))local('使用此 Cairn 实例的本地账号。');}); // the local form still works without it
}

function help(){
  const origin=session.public_url || location.origin;
  const d=dialog({title:'使用帮助',wide:true,body:`<div class="flow">
   <section><h4>接入日志</h4><p>${can('ingest_config')?'在数据源页面创建写入密钥，按向导将第一条日志送入 Cairn。发送端需要能访问当前服务地址。':'当前为只读账号。请联系管理员添加数据源或调整配置。'}</p></section>
   <section><h4>搜索与追踪</h4><p>按 <kbd>/</kbd> 聚焦搜索，点击直方图缩小时间范围。打开日志即可查看原文、字段和同一条 Trace 的事件。</p></section>
   <section><h4>连接 AI 助手</h4>${can('read_keys')?'':'<p>请向管理员申请范围合适的 AI 只读密钥。</p>'}${assistantSetup(origin+'/mcp')}</section>
   <div class="actions-row"><a class="btn btn--secondary btn--sm" href="/console/guide/10-collectors.html" target="_blank" rel="noopener">接入手册 ${ico('external')}</a><a class="btn btn--secondary btn--sm" href="/console/guide/12-api.html" target="_blank" rel="noopener">API 与 MCP ${ico('external')}</a></div>
   ${session.contact?`<section><h4>还需要帮助</h4><p>${contactLink()}，并附上组织 ID <code>${esc(session.tenant_id)}</code>。</p></section>`:''}
   <p class="muted">使用 <kbd>Esc</kbd> 关闭弹窗或详情。所有日期按浏览器的本地时区显示。</p></div>`});
  bindAssistants(d);
}

const noticeText={
  payment_failed:'订阅扣款失败。逾期 7 天会暂停写入新日志。',
  payment_writes_paused:'扣款逾期超过 7 天，新日志已暂停写入。',
  payment_lapsed:'扣款逾期超过 30 天，现在按免费套餐的限额执行。',
  bytes_full:'本月写入量已用完，新日志会被拒绝。',events_full:'本月写入条数已用完，新日志会被拒绝。',queries_full:'本月查询次数已用完，检索和 AI 查询会被拒绝。',
  bytes_near:'本月写入量即将用完。用完后新日志会被拒绝。',events_near:'本月写入条数即将用完。用完后新日志会被拒绝。',queries_near:'本月查询次数即将用完。用完后不能再检索。'
};
// What the operator has to say, and terms this person has yet to agree to.
// Hiding an announcement lasts; the terms stay until they are agreed to.
function showAnnouncements(){
  const key=n=>'cairn.announcement.'+n.id;
  const link=(url,text)=>`<a href="${esc(url)}" target="_blank" rel="noopener noreferrer">${text}</a>`;
  api('announcements').then(({items,terms})=>{
    const box=$('#announcements');
    if(!box)return;
    const shown=items.filter(n=>!localStorage.getItem(key(n)));
    box.innerHTML=(terms?info(`<strong>服务条款和隐私政策已更新</strong><p>请阅读${link(terms.terms_url,'服务条款')}和${link(terms.privacy_url,'隐私政策')}（版本 ${esc(terms.version)}）。</p>
        <button type="button" class="btn btn--secondary btn--sm" id="agree">我已阅读并同意</button>${alertBox}`,true):'')+
      shown.map((n,i)=>info(`<strong>${esc(n.title)}</strong><p class="announcement-text">${esc(n.text)}</p>
        ${n.url?link(n.url,'了解详情'):''} <button type="button" class="btn btn--link btn--sm" data-read="${i}">知道了</button>`)).join('');
    if(terms)$('#agree').onclick=e=>task(e.currentTarget,$('[role=alert]',box),async()=>{
      await api('terms','POST',{version:terms.version});
      $('#agree').closest('.callout').remove();toast('已记录你的同意');
    });
    $$('[data-read]',box).forEach(b=>b.onclick=()=>{localStorage.setItem(key(shown[b.dataset.read]),'1');b.closest('.callout').remove();});
  }).catch(()=>{}); // the page works without them
}

// What will stop, or has stopped, working. A nearing limit can be hidden until
// the browser is closed; anything already stopped cannot.
function showNotices(page){
  const key=n=>'cairn.notice.'+session.tenant_id+'.'+n.kind;
  api('notices').then(({items})=>{
    const box=$('#notices');
    const shown=items.filter(n=>noticeText[n.kind]&&!sessionStorage.getItem(key(n))&&!(page==='plan'&&n.kind.startsWith('payment')));
    if(!box||!shown.length)return;
    box.innerHTML=shown.map((n,i)=>info(`<span>${noticeText[n.kind]}${n.kind.endsWith('_near')?`已使用 ${n.percent}%。`:''}</span>
      ${page==='plan'?'':'<a href="/console/plan.html">查看套餐</a>'}
      ${n.kind.endsWith('_near')?`<button type="button" class="btn btn--link btn--sm" data-hide="${i}">暂不提醒</button>`:''}`,true)).join('');
    $$('[data-hide]',box).forEach(b=>b.onclick=()=>{sessionStorage.setItem(key(shown[b.dataset.hide]),'1');b.closest('.callout').remove();});
  }).catch(()=>{}); // the pages themselves still report a refusal
}

async function shell(){
  // Running the instance is not a role inside any organisation.
  const pages=navigation.filter(([,,,need])=>need==='platform'?session.platform_admin:can(need));
  const active=pages.find(([id])=>id===requestedPage)||pages[0];
  const page=active[0];
  if(page!==requestedPage)history.replaceState(null,'','/console/');
  document.title=active[2]+' · Cairn 控制台';
  root.innerHTML=`<div class="app">
   <aside class="app__side" id="side" aria-label="控制台导航">
    <div class="side-head">${brand}<button class="icon-btn app__menu-btn" id="hide-menu" aria-label="关闭导航">${ico('x')}</button></div>
    <nav class="side-nav" aria-label="主导航"><div class="side-nav__label">管理</div>
     ${pages.map(([id,icon,title])=>`<a class="side-link" href="/console/${id}.html" ${id===page?'aria-current="page"':''}>${ico(icon)}${title}</a>`).join('')}
    </nav>
    <div class="app__side-foot"><div class="identity"><div class="avatar">${esc((session.email||session.role||'?')[0].toUpperCase())}</div>
     <div><strong title="${esc(session.email||session.role)}">${esc(session.email||session.role)}</strong><span>${roleName(session.role)}</span></div></div>
     ${session.email?'<button type="button" class="btn btn--ghost btn--sm" id="account">账号设置</button>':''}
     <button class="btn btn--ghost btn--sm" id="logout">退出登录 ${ico('external')}</button></div>
   </aside>
   <div class="app__scrim"></div>
   <div class="app__main">
    <header class="app__top">
     <button id="menu" class="icon-btn app__menu-btn" aria-label="打开导航" aria-controls="side" aria-expanded="false">${ico('menu')}</button>
     <span class="project-pill"><span class="dot"></span><strong>${esc(session.project)}</strong><span class="badge">${esc(session.environment)}</span></span>
     <span class="spacer"></span><select class="select" id="organisation" aria-label="切换组织" hidden></select>${theme}<button class="icon-btn" id="help" aria-label="使用帮助">${ico('info')}</button>
    </header>
    <div id="announcements" class="app__notices" aria-live="polite"></div>
    <div id="notices" class="app__notices" aria-live="polite"></div>
    <main id="main" class="app__content">${busy()}</main>
   </div>
  </div>`;
  const small=matchMedia('(max-width: 64em)');
  const menu=$('#menu');
  const toggle=on=>{
    // The layout can already be narrow while WebKit is delivering the resize.
    const narrow=menu.getClientRects().length>0;
    const open=narrow&&on,wasOpen=!!$('.app.is-side-open');
    $('.app').classList.toggle('is-side-open',open);
    menu.setAttribute('aria-expanded',String(open));
    $('#side').inert=narrow&&!open;
    $('.app__main').inert=open;
    $('.skip-link').inert=open;
    document.documentElement.classList.toggle('menu-open',open);
    if(open&&!wasOpen)$('#hide-menu').focus();
  };
  toggle(false);
  small.onchange=()=>toggle(!!$('.app.is-side-open'));
  menu.onclick=()=>toggle(true);
  const close=()=>{toggle(false);menu.focus();};
  $('#hide-menu').onclick=$('.app__scrim').onclick=close;
  $('#help').onclick=help;
  api('organizations').then(({items,can_create})=>{
    const choose=$('#organisation');
    if(!choose||!items.length||items.length<2&&!can_create)return;
    choose.hidden=false;
    const names=orgNames(items);
    choose.innerHTML=options([...items.filter(o=>o.status!=='closed').map(o=>[o.id,names.get(o.id)+(o.status==='closing'?'（注销中）':o.status==='active'?'':'（已暂停）')]),...(can_create?[['','＋ 新建组织']]:[])],session.tenant_id);
    choose.onchange=()=>task(choose,null,async()=>{
      // Creating one, or undoing a closure, happens on the same screen.
      if(!choose.value||items.find(o=>o.id===choose.value)?.status==='closing'){choose.value=session.tenant_id;await onboarding(root,brand,theme);return;}
      await api('organizations/'+encodeURIComponent(choose.value)+'/session','POST',{});
      location.replace('/console/');
    });
  }).catch(()=>{}); // switching is a convenience; the page works without it
  showAnnouncements();
  if(can('usage_read'))showNotices(page);
  if($('#account'))$('#account').onclick=e=>task(e.currentTarget,null,account);
  $('#logout').onclick=e=>task(e.currentTarget,null,async()=>{
    const out=await api('logout','POST',{});
    location.assign(out.redirect||'/console/');
  });
  document.addEventListener('keydown',event=>{
    if(event.key==='Escape'&&$('.app.is-side-open'))close();
    if(event.key==='/'&&!event.ctrlKey&&!event.metaKey&&!event.altKey&&!$('dialog[open]')&&!event.target.matches('input,select,textarea,[contenteditable]')){
      event.preventDefault();
      const search=$('#log-q');
      if(search)search.focus();else location.assign('/console/logs.html?focus=1');
    }
  });
  try {
    const module=await import(`./${page}.js`);
    await module.mount($('#main'));
  } catch(err){loadError($('#main'),err,()=>location.reload());}
}

// An invitation arrives as a link and has to survive the trip to the provider.
const invite='cairn.invite';
function keepInvitation(){
  const token=new URLSearchParams(location.hash.slice(1)).get('invite');
  if(!token)return;
  sessionStorage.setItem(invite,token);
  history.replaceState(null,'',location.pathname);
}
async function join(){
  const token=sessionStorage.getItem(invite);
  if(!token||session.platform_admin)return;
  sessionStorage.removeItem(invite);
  try{
    Object.assign(session,await api('invitations/accept','POST',{token}));
    toast('已加入组织');
  }catch(err){toast(err.message);}
}

// The provider sends everyone back to /console/. The page they came for waits here.
const place='cairn.place';
function keepPlace(){
  // The address has lost it when an earlier try failed; that one still counts.
  if(location.pathname!=='/console/'||location.search)sessionStorage.setItem(place,location.pathname+location.search);
}
function returnToPlace(){
  const to=sessionStorage.getItem(place);
  sessionStorage.removeItem(place);
  if(!to?.startsWith('/console/')||location.pathname!=='/console/'||location.search)return false;
  location.replace(to);
  return true;
}
// Links in mail name the organisation they are about.
async function openOrganisation(){
  const here=new URL(location.href),org=here.searchParams.get('org');
  if(!org)return;
  here.searchParams.delete('org');
  history.replaceState(null,'',here.pathname+here.search+here.hash);
  if(!session.email||org===session.tenant_id)return;
  try{
    Object.assign(session,await api('organizations/'+encodeURIComponent(org)+'/session','POST',{}));
  }catch{toast('打不开链接所属的组织','error','你可能已不在那个组织中。现在显示的是当前组织。');}
}

async function boot(){
  keepInvitation();
  try{
    Object.assign(session,await api('session'));
    if(returnToPlace())return;
    await join();
    await openOrganisation();
    if(session.role&&session.organisation_status==='suspended'&&!session.platform_admin)await suspended(root,brand,theme);
    else if(session.role)await shell();else await onboarding(root,brand,theme);
  }
  catch(err){if(err.status===401)login();else loadError(root,err,boot);}
}
window.addEventListener('pageshow',e=>{if(e.persisted)location.reload();});
boot();
