import { $, $$, api, esc, ico, num, stamp, ago, pageHead, empty, table, busy, pages, toast, localTime,
  dialog, lock, confirmAction, revealKey, onForm, alertBox, task, pairList, options, info, session, can, copyText } from './ui.js';

const groups=[
  ['ai_read','AI 只读密钥','用于 MCP 和查询接口，可限定服务和可访问的时间。'],
  ['write','写入密钥','仅可写入日志。请给不同采集端分配独立的密钥。'],
  ['human_read','人工查询密钥','仅用于 /v1/query。可读取权限范围内的未脱敏内容，请勿提供给 AI 助手。']
];
// Query keys take data out of the console, so not every role may see them.
const visibleGroups=()=>groups.filter(([type])=>type==='write'||can('read_keys'));
const label={active:'有效',grace:'宽限期',expired:'已过期',revoked:'已吊销'};
const style={active:'success',grace:'warning',expired:'',revoked:'danger'};
let maxRate=1000000; // the server says what this organisation may set
const mask=k=>k.prefix+'••••'+k.last4;
const scopes=k=>k.services?.length?k.services.join('、'):'全部服务';
const windowText=k=>[k.since_days?'最近 '+k.since_days+' 天':'',k.since?stamp(k.since)+' 起':''].filter(Boolean).join(' · ')||'全部时间';
const createBtn=type=>`<button data-create="${type}" class="btn btn--secondary btn--sm">${ico('lock')}创建${type==='write'?'写入密钥':type==='human_read'?'人工查询密钥':' AI 只读密钥'}</button>`;

function create(type,services,reload){
  const read=type!=='write',human=type==='human_read';
  const d=dialog({title:'创建'+(human?'人工查询密钥':read?' AI 只读密钥':'写入密钥'),wide:true,
    body:`<form autocomplete="off">
      ${human?info('此密钥可以查询未脱敏内容，仅限可信人员使用。无法访问 MCP 或管理接口。',true):''}
      <label class="field">名称<input name="name" class="input" placeholder="${human?'运维排查':read?'故障排查助手':'生产环境采集器'}" required maxlength="100"></label>
      <fieldset class="field"><legend>可访问的服务</legend>
      <label class="check-row"><input type="checkbox" name="all">允许全部服务，包括未来新增的服务</label>
      <div id="scope-options" class="flow compact">
      ${services.length?`<div class="service-checks">${services.map(s=>`<label class="check-row"><input type="checkbox" name="services" value="${esc(s)}"><span class="mono">${esc(s)}</span></label>`).join('')}</div>`:''}
      <input class="input mono" name="more" aria-label="其他服务" placeholder="其他服务名称，用英文逗号分隔">
      </div></fieldset>
      ${read?`<div class="two-fields"><label class="field">最近可读天数<input class="input" type="number" name="days" min="0" max="36500" value="7" required><span class="field__hint">0 表示不设滚动窗口</span></label>
      <label class="field">最早可读时间（可选）<input class="input" type="datetime-local" name="since"><span class="field__hint">同时填写时取较晚的时间</span></label></div>`:''}
      ${read?'':`<label class="check-row"><input type="checkbox" name="browser">用于浏览器 SDK</label>
      <label class="field" id="browser-sites" hidden>允许的网页来源<input name="origins" class="input mono" placeholder="https://shop.example.com">
      <span class="field__hint">只选一个服务。最多 10 个 HTTPS 来源，用英文逗号分隔。浏览器中的密钥对访客可见，请使用独立服务和较低限额。</span></label>`}
      <div class="two-fields"><label class="field">每分钟请求上限<input class="input" type="number" name="rate" min="1" max="${maxRate}" value="${read?60:1000}" required></label>
      <label class="field">到期时间（可选）<input class="input" type="datetime-local" min="${localTime(Date.now())}" name="expires"></label></div>
      ${alertBox}<div class="modal__foot"><button data-close class="btn btn--ghost" type="button">取消</button>
      <button class="btn btn--primary" type="submit">创建密钥</button></div></form>`});
  $('[name=all]',d).onchange=e=>{$('#scope-options',d).hidden=e.target.checked;};
  if(!read)$('[name=browser]',d).onchange=e=>{
    const restricted=e.target.checked;
    const all=$('[name=all]',d), rate=$('[name=rate]',d);
    if(restricted){all.checked=false;$('#scope-options',d).hidden=false;}
    all.disabled=restricted;
    $('#browser-sites',d).hidden=!restricted;
    $('[name=origins]',d).required=restricted;
    rate.max=restricted?120:maxRate;
    rate.value=restricted?60:1000;
  };
  onForm($('form',d),async data=>{
    const selected=data.all?[]:[...$$('[name=services]:checked',d).map(input=>input.value),...data.more.split(',').map(s=>s.trim()).filter(Boolean)];
    if(!data.all&&!selected.length)throw new Error('请选择至少一个服务或明确允许全部服务。');
    const key={name:data.name.trim(),type,services:[...new Set(selected)],rate_limit:Number(data.rate)};
    if(data.browser){
      if(key.services.length!==1)throw new Error('浏览器写入密钥只能绑定一个服务。');
      key.origins=[...new Set(data.origins.split(',').map(s=>s.trim()).filter(Boolean).map(s=>{
        let u;
        try{u=new URL(s);}catch{throw new Error('请输入完整来源，例如 https://shop.example.com。');}
        if((u.protocol!=='https:'&&!(u.protocol==='http:'&&['127.0.0.1','localhost','[::1]'].includes(u.hostname)))||
           u.pathname!=='/'||u.search||u.hash||u.username||u.password||u.hostname.includes('*'))throw new Error('请填写 HTTPS 来源，不含路径、通配符或参数。');
        return u.origin;
      }))];
      if(!key.origins.length||key.origins.length>10)throw new Error('请提供 1 到 10 个网页来源。');
    }
    if(read)key.since_days=Number(data.days);
    if(data.since)key.since=new Date(data.since).toISOString();
    if(data.expires)key.expires_at=new Date(data.expires).toISOString();
    lock(d);
    let issued;
    try{issued=await api('keys','POST',key);}
    catch(err){lock(d,false);throw err;}
    d.finish();
    revealKey(issued.secret,'密钥已创建');
    reload(true);
  });
}

function rotate(key,reload){
  const d=dialog({title:'轮换密钥',desc:`将生成与「${key.name}」权限和到期时间相同的新密钥。`,
    body:`<form><div class="mono">${esc(mask(key))}</div>
      <label class="field">旧密钥宽限期（小时）<input class="input" type="number" min="0" max="720" value="24" required name="hours">
      <span class="field__hint">填写 0 会立即停用旧密钥。宽限期不会延长原有的到期时间。</span></label>
      ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--primary" type="submit">轮换密钥</button></div></form>`});
  onForm($('form',d),async data=>{
    lock(d);
    let issued;
    try{issued=await api('keys/'+key.id+'/rotate','POST',{confirm:true,grace_hours:Number(data.hours)});}
    catch(err){lock(d,false);throw err;}
    d.finish();revealKey(issued.secret,'已生成新密钥');reload(true);
  });
}

async function usage(key,reload){
  const {sources,key:k}=await api('keys/'+key.id+'/usage');
  const entries=[['密钥',mask(k)],['ID',k.id],['状态',label[k.status]],['服务',scopes(k)],['每分钟上限',num(k.rate_limit)],['创建时间',stamp(k.created_at)],['到期时间',k.expires_at?stamp(k.expires_at):'未设置']];
  if(k.created_by)entries.push(['创建或轮换人',(k.created_by_email||k.created_by)+(k.created_by_gone?'（已不是成员）':'')]);
  if(k.type!=='write')entries.push(['可读范围',windowText(k)]);
  if(k.origins?.length)entries.push(['网页来源',k.origins.join('、')]);
  if(k.source_id)entries.push(['数据源 ID',k.source_id]);
  if(k.grace_until)entries.push(['宽限期至',stamp(k.grace_until)]);
  const d=dialog({title:key.name,desc:'密钥信息与近 24 小时访问记录',wide:true,body:`<div class="flow">${pairList(entries)}
    ${k.status==='active'?`<form id="edit-rate"><div class="actions-row"><label class="field">修改每分钟上限<input class="input" type="number" name="limit" min="1" max="${k.origins?.length?120:maxRate}" value="${k.rate_limit}" required></label><button class="btn btn--secondary btn--sm" type="submit">更新限额</button></div>${alertBox}</form>`:''}
    <h4>请求来源 · ${num(k.uses24h)} 次</h4>
    ${sources.length?table(['来源 IP','请求数','最近请求'],sources.map(item=>`<tr><td class="mono">${esc(item.ip)}</td><td>${num(item.calls)}</td><td class="mono">${stamp(item.last_used_at)}</td></tr>`).join('')):'<p class="muted">近 24 小时暂无调用。</p>'}</div>`});
  if(k.status==='active')onForm($('form',d),async data=>{
    await api('keys/'+k.id+'/limit','PUT',{previous:k.rate_limit,rate_limit:Number(data.limit)});
    d.finish();toast('新限额已生效');await reload();
  });
}

function row(k,i){
  return `<tr data-row="${i}">
    <td><span class="cell-main">${esc(k.name)}${k.origins?.length?' <span class="badge">浏览器</span>':''}${k.type!=='write'&&k.created_by_gone&&['active','grace'].includes(k.status)?' <span class="badge badge--warning">创建人已离开</span>':''}</span><span class="cell-sub mono nowrap">${esc(mask(k))}</span></td>
    <td><span class="bounded mono">${esc(scopes(k))}</span><span class="cell-sub">${k.type!=='write'?esc(windowText(k))+' · ':''}${num(k.rate_limit)} 次/分</span></td>
    <td><span class="badge badge--${style[k.status]}">${label[k.status]}</span>${k.status==='grace'||k.expires_at?`<br><span class="cell-sub nowrap">${stamp(k.grace_until||k.expires_at)}</span>`:''}</td>
    <td class="nowrap" title="${stamp(k.last_used_at)}">${k.last_used_at?ago(k.last_used_at):'尚未使用'}<br><span class="cell-sub mono">${esc(k.last_ip||'—')}</span></td>
    <td class="num">${num(k.uses24h)}</td>
    <td class="actions"><button class="btn btn--link" data-usage>详情</button>
    ${k.status==='active'?'<button class="btn btn--link" data-rotate>轮换</button>':''}
    ${['active','grace'].includes(k.status)?'<button class="btn btn--link is-danger" data-revoke>吊销</button>':''}</td>
  </tr>`;
}

export async function mount(root) {
  root.innerHTML=pageHead('密钥管理','分开管理写入和查询密钥，按服务、时间和速率分配权限。',
     `<button class="btn btn--primary" id="create-key">${ico('lock')}创建密钥</button>${can('audit_read')?'<a class="btn btn--secondary" href="compliance.html#audit">查看审计</a>':''}`)+
    info('<strong>完整密钥仅在创建或轮换后显示一次。</strong>请立即保存到安全位置。遗失后可以轮换密钥或吊销后重新创建。')+
    visibleGroups().map(([type,title,note])=>`<section class="panel" id="${type}"><div class="panel__head"><div><h2>${title}</h2><p>${note}</p></div>${createBtn(type)}</div><div class="rows">${busy()}</div></section>`).join('')+
    info(`<strong>连接 AI 助手</strong><p>在 MCP 客户端选择 Streamable HTTP 模式，使用 AI 只读密钥作为 Bearer 凭证。</p>
      <div class="actions-row"><code>${esc(session.public_url||location.origin)}/mcp</code><button class="btn btn--link" id="copy-url">${ico('copy')}复制地址</button></div>
      <p>也可在日志详情中展开「用本机 AI 排查这条 Trace」，复制命令进行排查。<a class="setup-link" href="/console/guide/12-api.html#用本机模型排查一条-trace" target="_blank" rel="noopener noreferrer">查看配置说明</a></p>`);
  if(!can('read_keys'))$('#copy-url').closest('.actions-row').parentElement.hidden=true;
  $('#copy-url').onclick=e=>copyText((session.public_url||location.origin)+'/mcp',e.currentTarget);
  $('#create-key').onclick=()=>{
    const d=dialog({title:'创建密钥',desc:'选择密钥的使用场景。',body:visibleGroups().map(([type,title,note])=>
      `<button type="button" class="key-choice" data-kind="${type}">${ico('lock')}<span><strong>${title}</strong><small>${note}</small></span>${ico('arrow')}</button>`).join('')});
    $$('[data-kind]',d).forEach(b=>b.onclick=()=>{d.finish();$('#'+b.dataset.kind+' [data-create]').click();});
  };
  await Promise.all(visibleGroups().map(async ([type,title])=>{
    const section=$('#'+type);
    const reload=pages($('.rows',section),async cursor=>{
      const {items,next_cursor,max_rate}=await api('keys?type='+type+'&cursor='+encodeURIComponent(cursor));
      maxRate=max_rate;
      return {next_cursor,html:items.length?table(['名称 / 密钥','范围 / 限额','状态','最近使用','24h 调用','操作'],items.map(row).join('')):
        empty('暂无'+(title.startsWith('AI')?' ':'')+title,type==='write'?'通过数据源向导或右上角按钮创建写入密钥。':type==='human_read'?'为可信人员分配独立的查询密钥。':'为 AI 助手创建一个只读密钥，限定服务和时间范围。',createBtn(type),'lock'),
      bind:container=>{
        $$('[data-row]',container).forEach(tr=>{
          const k=items[Number(tr.dataset.row)];
          $('[data-usage]',tr).onclick=e=>task(e.currentTarget,null,()=>usage(k,reload));
          const change=$('[data-rotate]',tr),cancel=$('[data-revoke]',tr);
          if(change)change.onclick=()=>rotate(k,reload);
          if(cancel)cancel.onclick=e=>task(e.currentTarget,null,async()=>{
            const note=type==='write'?'使用此密钥的采集器将无法继续写入。':type==='human_read'?'使用此密钥的人员将无法继续查询。':'使用此密钥的 AI 助手将无法继续查询。';
            if(await confirmAction('吊销密钥？',`「${k.name}」(${mask(k)}) 将立即失效。${note}此操作无法撤销。`,'吊销密钥')){
              await api('keys/'+k.id+'/revoke','POST',{confirm:true});toast('密钥已吊销');await reload();
            }
          });
        });
      }};
    });
    section.addEventListener('click',e=>{
      const b=e.target.closest('[data-create]');
      if(b)task(b,null,async()=>create(type,(await api('services')).services,reload));
    });
    await reload();
  }));
}
