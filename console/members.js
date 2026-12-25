import { $, $$, api, ico, esc, stamp, pageHead, empty, table, busy, toast, session, dialog, confirmAction,
  onForm, alertBox, task, options, info, loadError, roleName, can, copyText } from './ui.js';
import { closeOrganisation, exportButton } from './onboarding.js';

const roles=[
  ['owner','所有者 — 全部权限，含所有者和账单'],
  ['admin','管理员 — 查询密钥、留存与删除、审计、成员'],
  ['operator','操作员 — 数据源、写入密钥、解析规则、告警'],
  ['viewer','只读用户 — 查看概览和检索日志']
];
const local={admin:'本地管理员账号',viewer:'本地只读账号'};

export async function mount(root) {
  // Only the platform administrator sees, and switches between, other tenants.
  const platform=Boolean(session.platform_admin);
  let tenants=(await api('tenants')).items; // others see only their own
  let tenant=session.tenant_id;
  const query=()=>tenant===session.tenant_id?'':'?tenant='+encodeURIComponent(tenant);
  const label=()=>tenants.find(t=>t.id===tenant)?.name||tenant;
  // Another organisation only takes a first owner from the platform administrator.
  const other=()=>tenant!==session.tenant_id;
  const changeable=m=>!local[m.subject]&&!other()&&(m.role!=='owner'||can('owners'));

  // With sign-up on, people join by accepting an invitation. Only the first
  // owner of an ownerless organisation is still named directly.
  const invitations=(await api('login/options')).signup!=='';

  const renamable=can('owners');
  // The operator's own organisation cannot be closed.
  const closable=can('org_close')&&tenant!=='tenant_default';
  root.innerHTML=pageHead('成员','通过单点登录进入控制台的人，以及他们的角色。',
    (platform?'<button class="btn btn--secondary" id="new-tenant">新建组织</button>':'')+
    `<button class="btn btn--primary" id="add-member" hidden>${ico('lock')}添加成员</button>`)+
    info((invitations?'按邮箱邀请成员，对方接受后加入。':'用账号 ID（OIDC 的 <code>sub</code>）添加成员。')+'角色变更和移除会立即结束对方的登录。')+
    `<section class="panel">
      <div class="panel__head"><div><h2>成员列表</h2><p>组织 ID：<code id="tenant-id"></code></p></div>
      ${platform?'<select class="select" id="tenant" aria-label="组织"></select>':''}</div>
      <div id="members">${busy()}</div></section>
      <section class="panel" id="invite-panel" hidden><div class="panel__head"><div><h2>待接受的邀请</h2><p>链接 7 天内有效，只能由受邀邮箱使用。</p></div>
      <button type="button" class="btn btn--primary btn--sm" id="invite">按邮箱邀请</button></div><div id="sent-invitations"></div></section>`+
    (renamable?`<section class="panel"><div class="panel__head"><div><h2>组织名称</h2><p>显示在组织切换、邀请邮件和通知中。组织 ID 不变，密钥和接入配置不受影响。</p></div></div>
      <form class="panel__body flow compact" id="rename" autocomplete="off"><label class="field">名称<input class="input" name="name" required maxlength="100"></label>
      ${alertBox}<div><button class="btn btn--secondary btn--sm" type="submit">保存名称</button></div></form></section>`:'')+
    (closable?`<section class="panel"><div class="panel__head"><div><h2>导出与注销</h2><p>注销后本组织立即停用，7 天内所有者可以撤销，之后数据会被删除。</p></div></div>
      <div class="panel__body"><p class="muted">注销前请先导出需要保留的日志。导出文件为 NDJSON，一行一条。</p>
      <div class="actions-row"><button type="button" class="btn btn--secondary btn--sm" id="export">导出全部日志</button>
      <button type="button" class="btn btn--danger btn--sm" id="close-org">注销组织</button></div><div class="error-note" id="export-error" role="alert" hidden></div></div></section>`:'');
  const drawTenants=()=>{
    $('#tenant-id').textContent=tenant;
    if(platform)$('#tenant').innerHTML=options(tenants.map(t=>[t.id,t.name+(t.status==='active'?'':'（已暂停）')]),tenant);
  };

  async function load(){
    const box=$('#members'),asked=tenant;
    let items;
    try{({items}=await api('members'+query()));}
    catch(err){
      // Changing your own role ends your session.
      if(err.status===401){location.replace('/console/');return;}
      loadError(box,err,load);return;
    }
    if(asked!==tenant)return;
    // Elsewhere, adding is only possible while there is no owner.
    $('#add-member').hidden=other()?items.some(m=>m.role==='owner'):invitations;
    if(!items.length){box.innerHTML=empty('还没有成员','添加第一位所有者后，对方才能通过单点登录进入。','','lock');return;}
    box.replaceChildren();
    box.innerHTML=table(['账号','角色','加入时间','操作'],items.map((m,i)=>`<tr data-row="${i}">
      <td><span class="cell-main mono">${esc(m.email||m.subject)}</span>${local[m.subject]?`<span class="cell-sub">${local[m.subject]}</span>`:m.email?`<span class="cell-sub mono">${esc(m.subject)}</span>`:''}</td>
      <td>${esc(roleName(m.role))}</td><td class="mono">${stamp(m.created_at)}</td>
      <td class="actions">${!changeable(m)?'<span class="muted">—</span>':'<button class="btn btn--link" data-edit>改角色</button><button class="btn btn--link is-danger" data-remove>移除</button>'}</td></tr>`).join(''));
    $$('[data-row]',box).forEach(tr=>{
      const m=items[Number(tr.dataset.row)];
      const edit=$('[data-edit]',tr),remove=$('[data-remove]',tr);
      if(edit)edit.onclick=e=>task(e.currentTarget,null,async()=>editor(m,await queryKeys(m)));
      if(remove)remove.onclick=e=>task(e.currentTarget,null,async()=>{
        await removal(m);
      });
    });
  }

  // Someone who has seen a query key can read logs with it after leaving, or
  // with a role that may not make one.
  async function queryKeys(m){
    const all=await Promise.all(['ai_read','human_read'].map(async type=>{
      const found=[];
      for(let cursor='';;){
        const {items,next_cursor}=await api('keys?limit=200&type='+type+'&cursor='+encodeURIComponent(cursor));
        found.push(...items);
        if(!(cursor=next_cursor))return found;
      }
    }));
    return all.flat().filter(k=>k.created_by===m.subject&&['active','grace'].includes(k.status));
  }
  const revokeChoice=keys=>`<label class="check-row"><input type="checkbox" name="revoke" checked>同时吊销对方创建或轮换的 ${keys.length} 个查询密钥</label>
       <p class="field__hint">${esc(keys.map(k=>k.name).join('、'))}。保留的密钥仍可读取日志；吊销后，正在使用它们的工具会停止工作。</p>`;

  async function removal(m){
    const keys=await queryKeys(m);
    const d=dialog({title:'移除成员？',desc:m.email||m.subject,body:`<form autocomplete="off">
      <p class="muted">对方的登录立即结束，发出的邀请失效，不能再进入${other()?`「${esc(label())}」`:'本组织'}。</p>
      ${keys.length?revokeChoice(keys):''}
      <p class="field__hint">写入密钥不受影响。</p>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
      <button class="btn btn--danger" type="submit">移除成员</button></div></form>`});
    onForm($('form',d),async data=>{
      const {revoked_keys:n}=await api('members/'+encodeURIComponent(m.subject)+query(),'DELETE',{confirm:true,revoke_keys:Boolean(data.revoke)});
      d.finish();toast(n?`成员已移除，吊销了 ${n} 个密钥`:'成员已移除');
      await Promise.all([load(),loadInvitations()]);
    });
  }

  function editor(member,keys=[]){
    const d=dialog({title:member?'修改角色':'添加成员',desc:'组织：'+label(),body:`<form autocomplete="off">
      <label class="field">账号 ID<input class="input mono" name="subject" required maxlength="200" autocapitalize="none" value="${esc(member?.subject||'')}" ${member?'readonly':''}></label>
      <label class="field">角色<select class="select" name="role">${options(other()?roles.slice(0,1):roles.filter(([id])=>id!=='owner'||can('owners')),member?.role||(other()?'owner':'viewer'))}</select></label>
      ${keys.length?`<div id="old-keys" class="flow compact" hidden>${revokeChoice(keys)}</div>`:''}
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
      <button class="btn btn--primary" type="submit">保存</button></div></form>`});
    const role=$('[name=role]',d);
    const lower=()=>['operator','viewer'].includes(role.value)&&role.value!==member?.role;
    if(keys.length)role.onchange=()=>{$('#old-keys',d).hidden=!lower();};
    onForm($('form',d),async data=>{
      const subject=data.subject.trim();
      if(local[subject])throw new Error('admin 和 viewer 是本地账号的名称，单点登录不接受。');
      const {revoked_keys:n}=await api('members/'+encodeURIComponent(subject)+query(),'PUT',{subject,role:data.role,revoke_keys:lower()&&Boolean(data.revoke)});
      d.finish();toast(n?`角色已更新，吊销了 ${n} 个密钥`:member?'角色已更新':'成员已添加');await load();
    });
  }

  async function loadInvitations(){
    if(!invitations)return;
    $('#invite-panel').hidden=false;
    const box=$('#sent-invitations');
    let items;
    try{({items}=await api('invitations'+query()));}
    catch(err){loadError(box,err,loadInvitations);return;}
    box.innerHTML=items.length?table(['邮箱','角色','到期时间','操作'],items.map((i,n)=>`<tr data-row="${n}">
      <td class="mono">${esc(i.email)}</td><td>${esc(roleName(i.role))}</td><td class="mono">${stamp(i.expires_at)}</td>
      <td class="actions">${!other()&&(i.role!=='owner'||can('owners'))?'<button class="btn btn--link is-danger" data-revoke>撤销</button>':'<span class="muted">—</span>'}</td></tr>`).join(''))
      :'<p class="muted panel__body">没有待接受的邀请。</p>';
    $$('[data-revoke]',box).forEach(b=>b.onclick=e=>task(e.currentTarget,null,async()=>{
      const i=items[Number(b.closest('[data-row]').dataset.row)];
      if(!await confirmAction('撤销邀请？',`发给 ${i.email} 的链接将立即失效。`,'撤销邀请'))return;
      await api('invitations/'+encodeURIComponent(i.id),'DELETE',{confirm:true});
      toast('邀请已撤销');await loadInvitations();
    }));
  }

  $('#invite').onclick=()=>{
    const allowed=other()?roles.slice(0,1):roles.filter(([id])=>id!=='owner'||can('owners'));
    const d=dialog({title:'邀请成员',desc:'组织：'+label(),body:`<form autocomplete="off">
      <label class="field">邮箱<input class="input" type="email" name="email" required maxlength="254"></label>
      <label class="field">角色<select class="select" name="role">${options(allowed,other()?'owner':'viewer')}</select></label>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
      <button class="btn btn--primary" type="submit">邀请</button></div></form>`});
    onForm($('form',d),async data=>{
      const {path,email:mail}=await api('invitations'+query(),'POST',{email:data.email.trim(),role:data.role});
      const link=(session.public_url||location.origin)+path;
      d.finish();await loadInvitations();
      const [title,desc]={
        sent:['邀请邮件已发出','对方没收到时，可以把这个链接发给他们。链接只显示这一次。'],
        failed:['邮件没有发出','邀请仍然有效。请把链接发给对方，链接只显示这一次。'],
        limited:['今天的邀请邮件已达上限','邀请仍然有效。请把链接发给对方，链接只显示这一次。']
      }[mail]||['把链接发给对方','链接只显示这一次。'];
      const shown=dialog({title,desc,
        body:`<div class="secret-box"><span>${esc(link)}</span><button type="button" class="btn btn--secondary btn--sm">复制</button></div>`});
      $('.secret-box button',shown).onclick=e=>copyText(link,e.currentTarget);
    });
  };

  $('#add-member').onclick=()=>editor();
  if(renamable){
    const own=tenants.find(t=>t.id===session.tenant_id);
    const field=$('#rename [name=name]');
    field.value=own?.name||'';
    onForm($('#rename'),async data=>{
      const wanted=data.name.trim();
      const {name}=await api('organization','PUT',{name:wanted});
      field.value=name;
      toast('组织名称已更新');
      const shown=$('#organisation option:checked');
      if(shown)shown.textContent=name;
      if(own)own.name=name;
      drawTenants();
    });
  }
  if(closable)exportButton();
  if(closable)$('#close-org').onclick=e=>task(e.currentTarget,null,async()=>{
    const {items}=await api('organizations');
    const name=items.find(o=>o.current)?.name||'';
    closeOrganisation(name);
  });
  if(platform){
    $('#tenant').onchange=e=>{tenant=e.target.value;drawTenants();$('#members').innerHTML=busy();load();loadInvitations();};
    $('#new-tenant').onclick=()=>{
      const d=dialog({title:'新建组织',desc:'创建后请添加它的第一位所有者。',body:`<form autocomplete="off">
        <label class="field">组织 ID<input class="input mono" name="id" required maxlength="100" autocapitalize="none" pattern="[a-z0-9_\\-]+">
        <span class="field__hint">小写字母、数字、下划线和连字符。登录时填写，创建后不能修改。</span></label>
        <label class="field">名称<input class="input" name="name" required maxlength="200"></label>
        ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button>
        <button class="btn btn--primary" type="submit">创建组织</button></div></form>`});
      onForm($('form',d),async data=>{
        const created=await api('tenants','POST',{id:data.id,name:data.name.trim(),status:'active'});
        tenants=(await api('tenants')).items;tenant=created.id;
        d.finish();toast('组织已创建');drawTenants();await load();
      });
    };
  }
  drawTenants();
  await Promise.all([load(),loadInvitations()]);
}
