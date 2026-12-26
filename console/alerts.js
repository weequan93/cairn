import { $, $$, api, ico, esc, num, bytes, stamp, ago, pageHead, empty, table, busy, toast, info,
  dialog, confirmAction, onForm, alertBox, task, options, loadError, can } from './ui.js';

const MB=1e6;
// id, name, unit in the form, how many of the stored unit that is
const metrics={
  error_logs:['错误日志条数','条',1],
  ingest_events:['写入条数','条',1],
  ingest_bytes:['写入量','MB',MB],
  query_calls:['查询次数','次',1]
};
const quota={quota_bytes:'本月写入量接近套餐上限',quota_events:'本月写入条数接近上限',quota_queries:'本月查询次数接近套餐上限'};
const severities={info:'提示',warning:'警告',critical:'严重'};
const tone={info:'',warning:'warning',critical:'danger'};
const span=m=>m%1440===0?`${m/1440} 天`:m%60===0?`${m/60} 小时`:`${m} 分钟`;
const amount=(metric,v)=>metric==='ingest_bytes'?bytes(v):`${num(v)} ${metrics[metric]?.[1]||''}`;
const below=r=>r.condition==='below';
const condition=r=>`${span(r.window_minutes)}内${metrics[r.metric]?.[0]||r.metric}${below(r)?'低于':'达到'} ${amount(r.metric,r.threshold)}`;
const scope=r=>[r.service?'服务 '+r.service:'',r.query?'包含「'+r.query+'」':''].filter(Boolean).join(' · ');
const scoped=metric=>metric==='error_logs'||metric==='ingest_events';
const deliveries={delivered:'群或 Webhook 已通知',failed:'群或 Webhook 通知失败',retrying:'群或 Webhook 重试中',pending:'等待通知群或 Webhook'};

// Group chats get a readable message; the server knows them by the same hosts.
const chats={'hooks.slack.com':'Slack','open.feishu.cn':'飞书','open.larksuite.com':'Lark','oapi.dingtalk.com':'钉钉','qyapi.weixin.qq.com':'企业微信'};
const chatNotes={
  Slack:'消息会发到这个 Slack 频道。',企业微信:'消息会发到这个企业微信群。',
  飞书:'消息会发到这个飞书群。机器人开启了签名校验时，请在下面填写密钥。',Lark:'消息会发到这个 Lark 群。机器人开启了签名校验时，请在下面填写密钥。',
  钉钉:'消息会发到这个钉钉群。机器人的安全设置选「加签」时，请在下面填写密钥；选「自定义关键词」时，关键词填 Cairn。'
};
const deliveryError=text=>text.replace('the chat refused the message:','群机器人拒收：').replace('unexpected answer from the chat','对方没有返回预期的结果')
  .replace('webhook could not be reached','连不上这个地址').replace(/^webhook status (\d+)$/,'对方返回状态码 $1');
const chatOf=address=>{try{const u=new URL(address);return u.protocol==='https:'?chats[u.host]:undefined;}catch{return undefined;}};

const mails={sent:'邮件已发送',failed:'邮件发送失败',partial:'部分收件人未收到邮件',limited:'已达每日邮件上限',no_recipient:'没有可用的收件邮箱',pending:'等待发送邮件',sending:'正在发送邮件'};

function editor(rule,mail,known,reload){
  const services=[...new Set([...known,rule?.service].filter(Boolean))];
  const metric=rule?.metric||'error_logs';
  const d=dialog({title:rule?'编辑告警规则':'新建告警规则',wide:true,body:`<form autocomplete="off">
    <label class="field">名称<input class="input" name="name" required maxlength="100" placeholder="例如：支付服务报错过多" value="${esc(rule?.name||'')}"></label>
    <label class="field">监控内容<select class="select" name="metric">${options([...Object.entries(metrics).map(([id,[name]])=>[id,name]),...(metrics[metric]?[]:[[metric,metric]])],metric)}</select>
    <span class="field__hint" id="metric-note"></span></label>
    <div class="two-fields" id="scope">
     <label class="field">只看这个服务<select class="select" name="service">${options([['','全部服务'],...services.map(s=>[s,s])],rule?.service||'')}</select></label>
     <label class="field">只看包含关键词的日志（可选）<input class="input" name="query" maxlength="60" autocomplete="off" placeholder="例如 timeout" value="${esc(rule?.query||'')}"></label>
    </div>
    <div class="two-fields">
     <label class="field">什么时候告警<select class="select" name="condition">${options([['above','达到或超过设定数量'],['below','低于设定数量（例如收不到日志）']],rule?.condition||'above')}</select></label>
     <label class="field">统计最近（分钟）<input class="input" type="number" name="window" min="1" max="10080" required value="${rule?.window_minutes||5}"></label>
    </div>
    <div class="two-fields">
     <label class="field"><span>数量（<span id="unit"></span>）</span><input class="input" type="number" name="threshold" min="0" step="1" required value="${rule?rule.threshold/(metrics[metric]?.[2]||1):10}">
     <span class="field__hint" id="limit-note"></span></label>
     <label class="field">持续告警时，隔多久再提醒（分钟）<input class="input" type="number" name="cooldown" min="1" max="10080" required value="${rule?Math.max(1,rule.cooldown_minutes):60}"></label>
    </div>
    <div class="two-fields">
     <label class="field">级别<select class="select" name="severity">${options(Object.entries(severities),rule?.severity||'warning')}</select></label>
    </div>
    ${mail?`<label class="check-row"><input type="checkbox" name="email" ${!rule||rule.email?'checked':''}>发邮件给组织的所有者和管理员</label>`:''}
    <label class="field">通知地址（群机器人或 Webhook，可选）<input class="input mono" type="url" name="url" placeholder="${rule?.webhook_host?'保持不变：'+esc(rule.webhook_host):'https://'}" autocapitalize="none" spellcheck="false">
    <span class="field__hint" id="url-note"></span></label>
    <label class="field" id="secret-field"><span id="secret-name"></span><input class="input mono" name="secret" maxlength="200" autocapitalize="none" spellcheck="false" >
    <span class="field__hint" id="secret-note"></span></label>
    ${rule?.webhook_host?'<label class="check-row"><input type="checkbox" name="clear">不再发送通知</label>':''}
    ${alertBox}<div class="modal__foot"><button data-close type="button" class="btn btn--ghost">取消</button><button class="btn btn--primary" type="submit">保存</button></div></form>`});
  const choose=$('[name=metric]',d),limit=$('[name=threshold]',d),when=$('[name=condition]',d),range=$('[name=window]',d);
  const describe=()=>{
    const narrow=scoped(choose.value)&&($('[name=service]',d).value||$('[name=query]',d).value.trim());
    $('#scope',d).hidden=!scoped(choose.value);
    range.max=narrow?1440:10080;
    $('#limit-note',d).textContent=when.value==='below'?'填 1 表示一条都没有时告警。':'';
    const [,unit]=metrics[choose.value]||['',''];
    $('#unit',d).textContent=unit;
    // A stored size need not be a whole number of megabytes.
    limit.step=choose.value==='ingest_bytes'?'any':'1';
    $('#metric-note',d).textContent=[choose.value==='error_logs'?'级别为 ERROR 或 FATAL 的日志。':'',scoped(choose.value)?(narrow?'按日志自身的时间统计，最多回看 1440 分钟。迟到的日志可能漏计。':'按收到的时间统计。'+(choose.value==='error_logs'?'导入的历史日志不计入。':'')):''].join('');
  };
  choose.onchange=describe;describe();
  $('[name=service]',d).onchange=describe;$('[name=query]',d).oninput=describe;
  const address=$('[name=url]',d);
  const destination=()=>{
    const typed=address.value.trim(),chat=typed?chatOf(typed):chats[rule?.webhook_host];
    $('#url-note',d).textContent=chat?chatNotes[chat]:'可以粘贴 Slack、飞书、钉钉或企业微信群机器人的地址。其他 HTTPS 地址会收到 JSON。告警开始、持续和结束时发送。';
    $('#secret-field',d).hidden=chat==='Slack'||chat==='企业微信';
    $('#secret-name',d).textContent=chat?'机器人的签名密钥（可选）':'签名密钥';
    $('[name=secret]',d).placeholder=!typed&&rule?.webhook_host?'地址不变时可留空':chat?'没有开启签名时留空':'填写通知地址时必填';
    $('#secret-note',d).textContent=(chat?'':'接收方用它核对请求确实来自 Cairn。')+'保存后不再显示。';
  };
  address.oninput=destination;destination();
  when.onchange=()=>{
    // The usual reason for a lower limit is that logs stopped coming.
    if(!rule&&when.value==='below'){choose.value='ingest_events';limit.value=1;range.value=Math.max(15,range.value);}
    describe();
  };
  onForm($('form',d),async data=>{
    const url=data.url.trim(),chat=chatOf(url),secret=$('#secret-field',d).hidden?'':data.secret.trim();
    const threshold=Math.round(Number(data.threshold)*(metrics[data.metric]?.[2]||1));
    if(threshold<1)throw new Error('告警数量必须大于 0。');
    if(url&&!data.clear){
      let u;
      try{u=new URL(url);}catch{throw new Error('请填写完整的通知地址。');}
      if(!chat&&(u.search||u.hash||u.username))throw new Error('通知地址不能带参数、锚点或账号。');
      if(!chat&&!secret)throw new Error('请填写签名密钥。');
    }
    if(!url&&secret&&!data.clear)throw new Error('请填写签名密钥对应的通知地址。');
    // Kept only while it still lies below the new limit.
    const recovery=rule&&rule.metric===data.metric&&rule.condition===data.condition&&(below(rule)?rule.recovery>=threshold:rule.recovery<=threshold)?rule.recovery:0;
    const body={name:data.name.trim(),metric:data.metric,window_minutes:Number(data.window),threshold,recovery,
      condition:data.condition,service:scoped(data.metric)?data.service:'',query:scoped(data.metric)?data.query.trim():'',
      cooldown_minutes:Number(data.cooldown),severity:data.severity,webhook_url:url,webhook_secret:secret};
    if(mail)body.email=Boolean(data.email);
    if(data.clear)Object.assign(body,{webhook_url:'',webhook_secret:'',clear_webhook:true});
    await api('alerts'+(rule?'/'+rule.id:''),rule?'PUT':'POST',body);
    d.finish();toast(rule?'告警规则已更新':'告警规则已创建');await reload();
  });
}

export async function mount(root){
  const plan=can('usage_read')?await api('plan'):{};
  const locked=plan.managed&&!plan.plan.alerts;
  const add=()=>locked?'':`<button type="button" class="btn btn--primary" data-add>${ico('alert')}新建规则</button>`;
  root.innerHTML=pageHead('告警','错误增多、写入量过大或收不到日志时提醒你。',add())+
    (locked?info(`当前的 ${esc(plan.plan.name)} 套餐不含告警，规则不会运行。<a href="/console/plan.html">查看套餐</a>`,true):'')+
    `<section class="panel"><div class="panel__head"><div><h2>告警规则</h2><p>每 30 秒检查一次。数值恢复正常并保持 10 分钟后才算结束，避免反复通知。</p></div></div><div id="rules">${busy()}</div></section>
    <section class="panel"><div class="panel__head"><div><h2>告警记录</h2><p>最近 200 条，包括套餐用量提醒。</p></div>
    <button type="button" class="icon-btn" id="refresh" aria-label="刷新告警">${ico('replay')}</button></div><div id="events">${busy()}</div></section>`;

  async function load(){
    let rules,events,mail,services;
    try{[{items:rules,email_available:mail},{items:events},{services}]=await Promise.all([api('alerts'),api('alerts/events'),api('services')]);}
    catch(err){loadError($('#rules'),err,load);$('#events').replaceChildren();return;}
    const last={};
    for(const e of events)last[e.rule_id]??=e;
    const state=r=>!r.enabled||locked?'<span class="badge">已停用</span>':r.last_error?`<span class="badge badge--warning">无法检查</span><br><span class="cell-sub">${r.last_error==='SCAN_BUDGET_EXCEEDED'||r.last_error==='TIMEOUT'?'日志太多，请缩短时间或指定服务':esc(r.last_error)}</span>`:last[r.id]?.state==='firing'
      ?`<span class="badge badge--danger">告警中</span><br><span class="cell-sub">${ago(last[r.id].occurred_at)}</span>`:'<span class="badge badge--success">正常</span>';
    $('#rules').innerHTML=rules.length?table(['名称','条件','状态','通知','操作'],rules.map((r,i)=>`<tr data-row="${i}">
      <td><span class="cell-main">${esc(r.name)}</span><span class="badge badge--${tone[r.severity]}">${severities[r.severity]||esc(r.severity)}</span></td>
      <td>${esc(condition(r))}${scope(r)?`<br><span class="cell-sub">${esc(scope(r))}</span>`:''}</td><td>${state(r)}</td>
      <td>${[mail&&r.email?'邮件':'',r.webhook_host?chats[r.webhook_host]||`<span class="mono bounded">${esc(r.webhook_host)}</span>`:''].filter(Boolean).join('<br>')||'<span class="muted">仅本页显示</span>'}</td>
      <td class="actions">${locked?'':`<button class="btn btn--link" data-edit>编辑</button><button class="btn btn--link" data-toggle>${r.enabled?'停用':'启用'}</button>${r.webhook_host||mail&&r.email?'<button class="btn btn--link" data-test>测试通知</button>':''}`}<button class="btn btn--link is-danger" data-remove>删除</button></td></tr>`).join(''))
      :empty('还没有告警规则',locked?'升级到包含告警的套餐后可以创建。':'例如：5 分钟内错误日志达到 10 条时提醒。',add(),'alert');
    $$('[data-add]',root).forEach(b=>b.onclick=()=>editor(null,mail,services,load));
    $$('[data-row]',$('#rules')).forEach(tr=>{
      const r=rules[Number(tr.dataset.row)];
      if($('[data-edit]',tr))$('[data-edit]',tr).onclick=()=>editor(r,mail,services,load);
      if($('[data-toggle]',tr))$('[data-toggle]',tr).onclick=e=>task(e.currentTarget,null,async()=>{
        const {name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity}=r;
        await api('alerts/'+r.id,'PUT',{name,metric,window_minutes,threshold,recovery,cooldown_minutes,severity,enabled:!r.enabled});
        toast(r.enabled?'告警规则已停用':'告警规则已启用');await load();
      });
      if($('[data-test]',tr))$('[data-test]',tr).onclick=e=>task(e.currentTarget,null,async()=>{
        const out=await api('alerts/'+r.id+'/test','POST',{});
        const failed=[out.error?'群或 Webhook：'+deliveryError(out.error):'',out.mail_failed?'邮件没有发出，请联系运营方检查邮件服务':''].filter(Boolean);
        if(failed.length)throw new Error('测试消息没有全部送达。'+failed.join('；')+'。');
        toast('测试消息已发出','success',[r.webhook_host?'请到群里或接收端确认收到。':'',out.mailed_to?`测试邮件只发给你：${out.mailed_to}。`:''].filter(Boolean).join(''));
      });
      $('[data-remove]',tr).onclick=e=>task(e.currentTarget,null,async()=>{
        if(!await confirmAction('删除告警规则？',`「${r.name}」将不再检查，它的告警记录也会删除。只想暂停请用「停用」。`,'删除规则'))return;
        await api('alerts/'+r.id,'DELETE',{confirm:true});toast('告警规则已删除');await load();
      });
    });
    $('#events').innerHTML=events.length?table(['时间','规则','状态','数值','通知'],events.map(e=>{
      const metric=e.metric||e.detail.split('=')[0];
      return `<tr><td class="mono nowrap">${stamp(e.occurred_at)}</td><td>${esc(quota[metric]||e.rule_name||'')}</td>
      <td>${e.state==='firing'?`<span class="badge badge--danger">${quota[metric]?'提醒':'告警'}</span>`:'<span class="badge badge--success">已恢复</span>'}</td>
      <td class="num">${esc(amount(metric.replace('quota_bytes','ingest_bytes'),e.value))}</td>
      <td>${[mails[e.mail_status],deliveries[e.delivery_status]].filter(Boolean).join('<br>')||'—'}${['failed','retrying'].includes(e.delivery_status)&&e.delivery_error?`<br><span class="cell-sub">${esc(deliveryError(e.delivery_error))}</span>`:''}</td></tr>`;
    }).join('')):'<p class="muted panel__body">还没有告警记录。</p>';
  }
  $('#refresh').onclick=e=>task(e.currentTarget,null,load);
  await load();
}
