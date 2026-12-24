import { $, $$, api, session, can, esc, ico, dialog, task, onForm, alertBox, bytes, num, stamp } from './ui.js';

// Shown to a signed-in account that belongs to no organisation yet.
export async function onboarding(root, brand, theme) {
  const {items,can_create}=await api('organizations');
  const usable=items.filter(o=>o.status==='active'||o.status==='suspended');
  const leaving=items.filter(o=>o.status==='closing'||o.status==='closed');
  const closure=o=>o.status==='closed'
    ?`<p class="muted"><strong>${esc(o.name)}</strong> 已于 ${stamp(o.purged_at)} 删除：${num(o.removed_files||0)} 个文件，${bytes(o.removed_bytes||0)}。</p>`
    :`<p class="muted"><strong>${esc(o.name)}</strong> 正在注销，数据将在 ${stamp(o.purge_after)} 删除。</p>`+
      (o.role==='owner'?`<button type="button" class="btn btn--secondary" data-restore="${esc(o.id)}">撤销注销 ${esc(o.name)}</button>`:'');
  document.title='开始使用 · Cairn 控制台';
  root.innerHTML=`<main class="login" id="main">
   <div class="login-top">${brand}${theme}</div>
   <div class="login-center"><div class="login-card panel">
    <div class="login-intro"><span class="login-symbol">${ico('layers')}</span>
     <h1>${can_create?'创建你的组织':'你还没有加入组织'}</h1>
     <p>${esc(session.email)}</p></div>
    ${leaving.length?`<div class="flow">${leaving.map(closure).join('')}${alertBox}</div>`:''}
    ${usable.length?`<div class="flow">${usable.map(o=>`<button type="button" class="btn btn--secondary" data-org="${esc(o.id)}">进入 ${esc(o.name)}${o.status==='active'?'':'（已暂停）'}</button>`).join('')}${alertBox}</div>`:''}
    ${can_create?`<form class="flow" id="new-org">
      <label class="field">组织名称<input class="input" name="name" required maxlength="100" autocomplete="organization"></label>
      ${alertBox}<button class="btn btn--primary" type="submit">创建组织 ${ico('arrow')}</button>
      <p class="field__hint">免费套餐：每月写入 1 GB、查询 1000 次。</p></form>`
    :'<p class="muted">请向组织管理员索取邀请链接，并用收到邀请的邮箱登录。</p>'}
    <button type="button" class="btn btn--ghost" id="leave">退出登录</button>
   </div></div></main>`;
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

function leaveButton(){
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
  const others=items.filter(o=>!o.current&&o.status==='active');
  const owner=can('org_close');
  document.title='组织已暂停 · Cairn 控制台';
  root.innerHTML=`<main class="login" id="main">
   <div class="login-top">${brand}${theme}</div>
   <div class="login-center"><div class="login-card panel">
    <div class="login-intro"><span class="login-symbol">${ico('alert')}</span>
     <h1>组织已暂停使用</h1><p>${esc(name)}</p></div>
    <p>运营方暂停了这个组织。写入、检索和所有密钥都已停用，日志仍然保留，暂停期间不会扣款。请联系运营方了解原因。</p>
    ${owner?`<div class="flow"><p class="muted">作为所有者，你仍可以导出日志，或注销组织。</p>
     <a class="btn btn--secondary" href="/api/v1/organization/export" download>导出全部日志</a>
     <button type="button" class="btn btn--danger" id="close-org">注销组织</button></div>`:'<p class="muted">需要导出日志时，请联系组织的所有者。</p>'}
    ${others.length?`<div class="flow">${others.map(o=>`<button type="button" class="btn btn--secondary" data-org="${esc(o.id)}">进入 ${esc(o.name)}</button>`).join('')}${alertBox}</div>`:''}
    <button type="button" class="btn btn--ghost" id="leave">退出登录</button>
   </div></div></main>`;
  if(owner)$('#close-org').onclick=()=>closeOrganisation(name);
  enterButtons(root);
  leaveButton();
}
