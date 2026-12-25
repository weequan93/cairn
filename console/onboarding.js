import { orgNames, $, $$, api, session, can, esc, ico, dialog, confirmAction, roleName, toast, task, onForm, alertBox, bytes, num, stamp, ago, contactLink } from './ui.js';
import { showAnnouncements } from './announcements.js';

// Shown to a signed-in account that belongs to no organisation yet.
export async function onboarding(root, brand, theme) {
  const {items,invitations,can_create}=await api('organizations');
  const usable=items.filter(o=>o.status==='active'||o.status==='suspended');
  const names=orgNames(items);
  const leaving=items.filter(o=>o.status==='closing'||o.status==='closed');
  const closure=o=>o.status==='closed'
    ?`<p class="muted"><strong>${esc(names.get(o.id))}</strong> 已于 ${stamp(o.purged_at)} 删除：${num(o.removed_files||0)} 个文件，${bytes(o.removed_bytes||0)}。</p>`
    :`<p class="muted"><strong>${esc(names.get(o.id))}</strong> 正在注销，数据将在 ${stamp(o.purge_after)} 删除。</p>`+
      (o.role==='owner'?`<button type="button" class="btn btn--secondary" data-restore="${esc(o.id)}">撤销注销 ${esc(names.get(o.id))}</button>`:'');
  document.title='开始使用 · Cairn 控制台';
  root.innerHTML=`<main class="login" id="main">
   <div class="login-top">${brand}${theme}</div><div id="announcements" class="app__notices" aria-live="polite"></div>
   <div class="login-center"><div class="login-card panel">
    <div class="login-intro"><span class="login-symbol">${ico('layers')}</span>
     <h1>${invitations.length?'你收到了邀请':can_create?'创建你的组织':'你还没有加入组织'}</h1>
     <p>${esc(session.email)}</p></div>
    ${invitations.length?`<div id="invited" class="flow compact">${invitationList(invitations)}</div>`:''}
    ${invitations.length&&can_create?'<h2 class="login-or">或者创建自己的组织</h2>':''}
    ${leaving.length?`<div class="flow">${leaving.map(closure).join('')}${alertBox}</div>`:''}
    ${usable.length?`<div class="flow">${usable.map(o=>`<button type="button" class="btn btn--secondary" data-org="${esc(o.id)}">进入 ${esc(names.get(o.id))}${o.status==='active'?'':'（已暂停）'}</button>`).join('')}${alertBox}</div>`:''}
    ${can_create?`<form class="flow" id="new-org">
      <label class="field">组织名称<input class="input" name="name" required maxlength="100" autocomplete="organization"></label>
      ${alertBox}<button class="btn btn--primary" type="submit">创建组织 ${ico('arrow')}</button>
      <p class="field__hint">免费套餐：每月写入 1 GB、查询 1000 次。</p></form>`
    :invitations.length?'':'<p class="muted">请组织的管理员邀请这个邮箱，收到邀请后刷新本页。</p>'}
    <button type="button" class="btn btn--ghost" id="account">账号设置</button>
    <button type="button" class="btn btn--ghost" id="leave">退出登录</button>
   </div></div></main>`;
  showAnnouncements();
  if(invitations.length)bindInvitations($('#invited'),invitations);
  enterButtons(root);
  $$('[data-restore]',root).forEach(b=>b.onclick=()=>task(b,b.parentNode.querySelector('[role=alert]'),async()=>{
    await api('organizations/'+encodeURIComponent(b.dataset.restore)+'/restore','POST',{});
    location.replace('/console/');
  }));
  if(can_create)onForm($('#new-org'),async data=>{
    await api('organizations','POST',{name:data.name.trim()});
    location.replace('/console/');
  });
  leaveButton();
}

// Invitations to the address this person signed in with, link or no link.
export const invitationList=items=>items.map((i,n)=>`<div class="list-line"><span><strong>${esc(i.organisation)}</strong> 邀请你加入<br><small class="muted">${esc(roleName(i.role))} · ${stamp(i.expires_at)} 前有效</small></span>
  <span class="actions-row"><button type="button" class="btn btn--ghost btn--sm" data-decline="${n}">拒绝</button><button type="button" class="btn btn--secondary btn--sm" data-join="${n}">加入</button></span></div>`).join('')+alertBox;
export function bindInvitations(root,items){
  $$('[data-join]',root).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',root),async()=>{
    await api('invitations/accept','POST',{id:items[b.dataset.join].id});
    location.replace('/console/');
  }));
  $$('[data-decline]',root).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',root),async()=>{
    const i=items[b.dataset.decline];
    if(!await confirmAction('拒绝邀请？',`「${i.organisation}」的邀请将从你的控制台移除。以后想加入，需要对方重新邀请。`,'拒绝邀请'))return;
    await api('invitations/'+encodeURIComponent(i.id)+'/decline','POST',{});
    b.closest('.list-line').remove();
    if($('.list-line',root))toast('邀请已拒绝');else location.reload();
  }));
}

function leaveButton(){
  $('#account').onclick=e=>task(e.currentTarget,null,account);
  $('#leave').onclick=e=>task(e.currentTarget,null,async()=>{
    const out=await api('logout','POST',{});
    location.assign(out.redirect||'/console/');
  });
}
function enterButtons(root){
  $$('[data-org]',root).forEach(b=>b.onclick=()=>task(b,b.parentNode.querySelector('[role=alert]'),async()=>{
    await api('organizations/'+encodeURIComponent(b.dataset.org)+'/session','POST',{});
    location.replace('/console/');
  }));
}

// Asks first: a refused download would only leave an error file behind.
export function exportButton(){
  $('#export').onclick=e=>task(e.currentTarget,$('#export-error'),async()=>{
    await api('organization/export?check=true');
    const link=document.createElement('a');
    link.href='/api/v1/organization/export';link.download='';
    document.body.append(link);link.click();link.remove();
  });
}

export function closeOrganisation(name){
  const d=dialog({title:'注销组织？',desc:'组织：'+name,body:`<form autocomplete="off">
    <p class="muted">所有成员立即退出，写入密钥和查询密钥立即失效，订阅不再续费。7 天内可以撤销；之后日志、设置和成员会被删除，无法找回。</p>
    <label class="field">输入组织名称确认<input class="input" name="confirm" required autocapitalize="none"></label>
    ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
    <button class="btn btn--danger" type="submit">注销组织</button></div></form>`});
  onForm($('form',d),async data=>{
    await api('organization/close','POST',{confirm:data.confirm});
    location.replace('/console/');
  });
}

// The only page of an organisation the operator has suspended.
export async function suspended(root,brand,theme){
  const {items}=await api('organizations');
  const name=items.find(o=>o.current)?.name||session.tenant_id;
  const names=orgNames(items);
  const others=items.filter(o=>!o.current&&o.status==='active');
  const owner=can('org_close');
  document.title='组织已暂停 · Cairn 控制台';
  root.innerHTML=`<main class="login" id="main">
   <div class="login-top">${brand}${theme}</div><div id="announcements" class="app__notices" aria-live="polite"></div>
   <div class="login-center"><div class="login-card panel">
    <div class="login-intro"><span class="login-symbol">${ico('alert')}</span>
     <h1>组织已暂停使用</h1><p>${esc(name)}</p></div>
    <p>运营方暂停了这个组织。写入、检索和所有密钥都已停用，日志继续按留存期保留，到期的照常删除。暂停期间不会扣款。请${contactLink()}了解原因。</p>
    ${owner?`<div class="flow"><p class="muted">作为所有者，你仍可以导出日志，或注销组织。</p>
     <button type="button" class="btn btn--secondary" id="export">导出全部日志</button>
     <button type="button" class="btn btn--danger" id="close-org">注销组织</button><div class="error-note" id="export-error" role="alert" hidden></div></div>`:'<p class="muted">需要导出日志时，请联系组织的所有者。</p>'}
    ${others.length?`<div class="flow">${others.map(o=>`<button type="button" class="btn btn--secondary" data-org="${esc(o.id)}">进入 ${esc(names.get(o.id))}</button>`).join('')}${alertBox}</div>`:''}
    <button type="button" class="btn btn--ghost" id="account">账号设置</button>
    <button type="button" class="btn btn--ghost" id="leave">退出登录</button>
   </div></div></main>`;
  showAnnouncements();
  if(owner){$('#close-org').onclick=()=>closeOrganisation(name);exportButton();}
  enterButtons(root);
  leaveButton();
}

// A person's own organisations and account, whatever their role.
export async function account(){
  const [{items:all},{items:devices}]=await Promise.all([api('organizations'),api('account/sessions')]);
  const items=all.filter(o=>o.status!=='closed');
  const names=orgNames(items);
  const state={suspended:' · 已暂停',closing:' · 注销中'};
  const d=dialog({title:'账号设置',desc:session.email,body:`<div class="flow">
    <section class="flow compact"><h4>我的组织</h4>
     ${items.length?items.map((o,i)=>`<div class="list-line"><span><strong>${esc(names.get(o.id))}</strong><br><small class="muted">${esc(roleName(o.role))}${state[o.status]||''}</small></span>
      <span class="spacer"></span><button type="button" class="btn btn--secondary btn--sm" data-leave="${i}">退出组织</button></div>`).join(''):'<p class="muted">你没有加入任何组织。</p>'}
     ${alertBox}</section>
    <section class="flow compact" id="devices"></section>
    <section class="flow compact"><h4>注销账号</h4>
     <p class="muted">删除你的邮箱、所有组织的成员身份和登录状态，无法撤销。组织的日志和审计记录会保留，审计中仍有你的账号 ID，以及别人邀请你时填写的邮箱。你是某个组织唯一的所有者时，需要先转交或注销该组织。</p>
     <form class="flow compact" autocomplete="off"><label class="field">输入你的邮箱确认<input class="input" name="confirm" required autocapitalize="none" spellcheck="false"></label>
     ${alertBox}<div><button class="btn btn--danger btn--sm" type="submit">注销账号</button></div></form></section></div>`});
  showDevices($('#devices',d),devices);
  $$('[data-leave]',d).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',d),async()=>{
    const o=items[b.dataset.leave];
    if(!await confirmAction('退出组织？',`你将无法再访问「${names.get(o.id)}」，重新加入需要对方再次邀请。你发出的邀请会失效；你创建的密钥仍归组织使用。`,'退出组织'))return;
    await api('organizations/'+encodeURIComponent(o.id)+'/leave','POST',{confirm:true});
    if(o.current){location.replace('/console/');return;}
    d.finish();toast('已退出组织');
  }));
  onForm($('form',d),async data=>{
    const out=await api('account','DELETE',{confirm:data.confirm});
    location.assign(out.redirect||'/console/');
  });
}

// "Chrome · macOS" from what the browser says of itself.
function deviceName(agent){
  const find=list=>list.find(([,test])=>test.test(agent))?.[0];
  const browser=find([['Edge',/Edg/],['Opera',/OPR\//],['Firefox',/Firefox|FxiOS/],['Chrome',/Chrome|CriOS/],['Safari',/Safari/]]);
  const system=find([['iPhone',/iPhone/],['iPad',/iPad/],['Android',/Android/],['Windows',/Windows/],['macOS',/Mac OS X/],['Linux',/Linux/]]);
  return [browser,system].filter(Boolean).join(' · ')||'未知设备';
}
function showDevices(box,items){
  const others=items.filter(s=>!s.current);
  box.innerHTML=`<h4>登录的设备</h4>
    ${items.map(s=>`<div class="list-line"><span><strong>${esc(deviceName(s.device))}</strong>${s.current?' <span class="badge badge--success">本机</span>':''}<br>
      <small class="muted">${s.ip?esc(s.ip)+' · ':''}${s.current?'登录于 '+stamp(s.signed_in_at):'最近使用 '+ago(s.last_used_at)}</small></span>
      ${s.current?'':`<button type="button" class="btn btn--secondary btn--sm" data-end="${esc(s.id)}">退出</button>`}</div>`).join('')}
    ${others.length>1?'<div><button type="button" class="btn btn--secondary btn--sm" data-end="">退出其他全部设备</button></div>':''}${alertBox}`;
  $$('[data-end]',box).forEach(b=>b.onclick=()=>task(b,$('[role=alert]',box),async()=>{
    await api('account/sessions'+(b.dataset.end?'/'+encodeURIComponent(b.dataset.end):''),'DELETE');
    showDevices(box,(await api('account/sessions')).items);toast('已退出');
  }));
}
