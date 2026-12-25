import { $, $$, api, ico, esc, num, bytes, stamp, pageHead, busy, task, toast, info, loadError, can, contactLink } from './ui.js';

const running=['active','trialing','past_due','unpaid','paused'];
const statusNames={free:'免费',active:'生效中',trialing:'试用中',past_due:'扣款失败',unpaid:'未付款',paused:'已暂停',canceled:'已取消',incomplete:'等待付款',incomplete_expired:'付款未完成'};

// A subscription the payment service has lost can be bought again.
const subscribing=p=>p.billed&&!p.missing_until&&running.includes(p.status);

const usage=(label,used,limit,format)=>{
  const share=limit?used/limit:0;
  return `<div class="field"><span>${label}：<strong>${format(used)}</strong> / ${format(limit)}</span>
    <div class="meter meter--${share>=1?'bad':share>=.8?'warn':'ok'}"><progress max="${limit}" value="${Math.min(used,limit)}" aria-label="${label}"></progress></div></div>`;
};

function current(p){
  const warnings=[];
  if(p.missing_until)warnings.push(`支付服务中找不到这个组织的订阅。${stamp(p.missing_until)} 之后会改为免费套餐。${can('billing')?'请在下面重新购买，或':'请让组织所有者处理，或'}联系运营方。`);
  if(p.writes_paused)warnings.push('付款逾期超过 7 天，新日志已暂停写入；已有数据仍可查询。更新付款方式后恢复。');
  else if(p.past_due_since)warnings.push(`${stamp(p.past_due_since)} 起扣款失败。逾期 7 天暂停写入，30 天后降为免费版。`);
  if(p.retention_days>p.plan.retention_days)warnings.push(`历史数据暂时仍保留 ${p.retention_days} 天。${p.keep_until?stamp(p.keep_until)+' 之后':'宽限期结束后'}只保留 ${p.plan.retention_days} 天，更早的数据会被删除，无法找回。`);
  if(p.used.members>p.plan.members)warnings.push(`现有 ${p.used.members} 名成员，超过套餐的 ${p.plan.members} 名。现有成员仍可使用，减少到上限以下或升级套餐后才能再邀请。`);
  // The organisation's own setting can be shorter than what it pays for.
  const shorter=p.kept_days<p.retention_days?`<p class="muted">留存策略设为默认保留 ${p.kept_days} 天，比套餐允许的短。${can('data_policy')?'<a href="/console/storage.html">调整留存策略</a>':'需要更久请联系组织的管理员。'}</p>`:'';
  const end=p.period_end?`<p class="muted">${p.cancelling?'订阅已取消，有效期至':'当前账期至'} ${stamp(p.period_end)}</p>`:'';
  return `<section class="panel"><div class="panel__head"><div><h2>当前套餐：${esc(p.plan.name)}</h2><p>状态：${esc(statusNames[p.status]||p.status)}。用量按自然月（UTC）计算。每次检索、翻页、自动刷新、下载检索结果、打开日志详情、规则回测与重新解析、查看解析失败样例、删除预估和 AI 查询各计一次查询。</p></div>
    ${p.billed&&!p.missing_until&&p.payments&&can('billing')?`<button type="button" class="btn btn--secondary btn--sm" id="portal">账单与付款方式 ${ico('external')}</button>`:''}</div>
    <div class="panel__body">${warnings.map(w=>info(esc(w),true)).join('')}
      ${usage('本月写入',p.used.bytes,p.plan.bytes_monthly,bytes)}
      ${usage('本月查询',p.used.queries,p.plan.queries_monthly,num)}
      ${usage('成员',p.used.members,p.plan.members,num)}
      <p>日志保留：最长 <strong>${p.retention_days} 天</strong> · 告警：<strong>${p.plan.alerts?'可用':'不含'}</strong></p>${shorter}${end}</div></section>`;
}

function choices(p){
  const subscribed=subscribing(p);
  const offered=(plan,interval)=>(p.offers||[]).includes(plan+'_'+interval);
  return `<div class="grid grid-3">${p.plans.map(plan=>{
    const mine=p.plan.id===plan.id;
    const buy=[['monthly',`按月 $${plan.price_usd}`],['yearly',`按年 $${plan.price_usd*10}`]]
      .filter(([interval])=>!subscribed&&can('billing')&&offered(plan.id,interval))
      .map(([interval,text],i)=>`<button type="button" class="btn btn--${i?'secondary':'primary'} btn--sm" data-plan="${plan.id}" data-interval="${interval}">${text}</button>`).join('');
    return `<section class="panel"><div class="panel__head"><div><h2>${esc(plan.name)}</h2><p>${plan.price_usd?`$${plan.price_usd} / 月`:'免费'}</p></div>${mine?'<span class="badge badge--accent">当前</span>':''}</div>
      <div class="panel__body"><p>每月写入 ${bytes(plan.bytes_monthly)}</p><p>每月查询 ${num(plan.queries_monthly)} 次</p><p>保留 ${plan.retention_days} 天</p>
      <p>最多 ${plan.members} 名成员</p><p>${plan.alerts?'包含告警':'不含告警'}</p>${buy?`<div class="actions-row">${buy}</div>`:''}</div></section>`;
  }).join('')}</div>`;
}

export async function mount(root) {
  root.innerHTML=pageHead('套餐','本组织的套餐、用量和付款。')+'<div id="plan" class="grid">'+busy()+'</div>';
  const box=$('#plan',root);
  const leave=(button,path,body)=>task(button,null,async()=>{
    try{location.assign((await api(path,'POST',body)).url);}
    catch(err){
      // Paid on another page: show the plan that is now current.
      if(['ALREADY_SUBSCRIBED','BILLING_RESET','NO_CUSTOMER'].includes(err.code))await load();
      throw err;
    }
  });
  const paid=new URLSearchParams(location.search).get('checkout')==='done';
  if(paid)history.replaceState(null,'',location.pathname);

  async function load(){
    try{show(await api('plan'));}
    catch(err){loadError(box,err,load);}
  }
  let shown;
  function show(p){
    shown=p;
    if(!p.managed){box.innerHTML=info('这个组织由运营方直接管理，限额和留存不按套餐计算。需要调整请'+contactLink()+'。');return;}
    let note;
    if(!p.payments)note=info('本实例没有启用在线支付。需要升级请'+contactLink()+'。');
    else if(!can('billing'))note=info('只有组织所有者可以购买或变更套餐。');
    else if(subscribing(p))note=info('升级、降级、发票和取消都在「账单与付款方式」里完成。');
    else note=info('付款在 Stripe 的页面完成，Cairn 不接触银行卡信息。');
    box.innerHTML=note+current(p)+choices(p);
    const portal=$('#portal',box);
    if(portal)portal.onclick=()=>leave(portal,'billing/portal',{});
    $$('[data-plan]',box).forEach(b=>b.onclick=()=>leave(b,'billing/checkout',{plan:b.dataset.plan,interval:b.dataset.interval}));
  }
  await load();
  if(paid&&shown&&!subscribing(shown)){
    toast('付款已提交，套餐会在确认后更新');
    // The confirmation arrives from Stripe to the server a little later.
    const until=Date.now()+120000;
    const look=async()=>{
      if(!box.isConnected)return;
      const p=await api('plan').catch(()=>null);
      if(!box.isConnected)return;
      if(p&&subscribing(p)){show(p);toast('套餐已更新','success','当前套餐：'+p.plan.name);}
      else if(Date.now()<until)setTimeout(look,5000);
      else toast('还没有收到付款确认','info','通常几分钟内会更新，请稍后刷新本页。超过 15 分钟仍没有变化时，请联系运营方。');
    };
    setTimeout(look,3000);
  }else if(paid&&shown)toast('套餐已更新','success','当前套餐：'+shown.plan.name);
}
