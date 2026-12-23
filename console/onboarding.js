import { $, $$, api, session, esc, ico, task, onForm, alertBox, bytes, num, stamp } from './ui.js';

// Shown to a signed-in account that belongs to no organisation yet.
export async function onboarding(root, brand, theme) {
  const {items,can_create}=await api('organizations');
  const usable=items.filter(o=>o.status==='active');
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
    ${usable.length?`<div class="flow">${usable.map(o=>`<button type="button" class="btn btn--secondary" data-org="${esc(o.id)}">进入 ${esc(o.name)}</button>`).join('')}${alertBox}</div>`:''}
    ${can_create?`<form class="flow" id="new-org">
      <label class="field">组织名称<input class="input" name="name" required maxlength="100" autocomplete="organization"></label>
      ${alertBox}<button class="btn btn--primary" type="submit">创建组织 ${ico('arrow')}</button>
      <p class="field__hint">免费套餐：每月写入 1 GB、查询 1000 次。</p></form>`
    :'<p class="muted">请向组织管理员索取邀请链接，并用收到邀请的邮箱登录。</p>'}
    <button type="button" class="btn btn--ghost" id="leave">退出登录</button>
   </div></div></main>`;
  $$('[data-org]',root).forEach(b=>b.onclick=()=>task(b,b.parentNode.querySelector('[role=alert]'),async()=>{
    await api('organizations/'+encodeURIComponent(b.dataset.org)+'/session','POST',{});
    location.replace('/console/');
  }));
  $$('[data-restore]',root).forEach(b=>b.onclick=()=>task(b,b.parentNode.querySelector('[role=alert]'),async()=>{
    await api('organizations/'+encodeURIComponent(b.dataset.restore)+'/restore','POST',{});
    location.replace('/console/');
  }));
  if(can_create)onForm($('#new-org'),async data=>{
    await api('organizations','POST',{name:data.name.trim()});
    location.replace('/console/');
  });
  $('#leave').onclick=e=>task(e.currentTarget,null,async()=>{
    const out=await api('logout','POST',{});
    location.assign(out.redirect||'/console/');
  });
}
