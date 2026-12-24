import { $, api, can, ico, esc, num, bytes, dollars, ago, stamp, status, pageHead, metric, plot, table, loadError, session, actionName, actorName, objectName } from './ui.js';

export async function mount(root) {
  const data=await api('overview');
  const add=`<a class="btn btn--primary" href="sources.html?new=1">${ico('bolt')}添加数据源</a>`;
  const logs='<a class="btn btn--secondary" href="logs.html">查看日志</a>';
  const fresh=!data.source_count&&!data.usage.files;
  root.innerHTML=pageHead('概览','过去 24 小时的写入、错误和存储用量。',(can('ingest_config')&&!fresh?add:'')+logs);
  if(fresh){
    root.insertAdjacentHTML('beforeend',`<section class="panel onboard">
     <div class="onboard-intro"><span class="icon-box">${ico('database')}</span>
     <h2>${can('ingest_config')?'添加第一个数据源':'尚未收到日志'}</h2>
     <p>${can('ingest_config')?'选择接入方式，复制配置，再发送一条日志验证连接。':'请联系管理员添加数据源。收到数据后，这里会显示写入趋势。'}</p>
     ${can('ingest_config')?add.replace('添加数据源','添加第一个数据源'):''}</div>
     <div class="onboard-flow" aria-hidden="true">
      <div class="flow-nodes"><span>${ico('terminal')}HTTP</span><span>${ico('cloud')}OTLP</span><span>${ico('box')}Docker</span></div>
      <svg viewBox="0 0 300 58" fill="none"><path d="M44 0v12q0 15 15 15h76q15 0 15 15v16M256 0v12q0 15-15 15h-76q-15 0-15 15v16M150 0v58" stroke="currentColor" stroke-width="1.5"/><circle cx="150" cy="27" r="4" fill="var(--accent)"/></svg>
      <div class="flow-target">${ico('layers')}Cairn</div>
     </div>
    </section>`);
    return;
  }
  // What storage costs is for the operator only.
  const cost=!session.platform_admin?'':data.usage.price_per_gb?`月估算 ${esc(dollars(data.usage.estimated_monthly))}`:'未设置存储单价';
  const ratio=data.usage.compressed_bytes?`压缩 ${(data.usage.raw_bytes/data.usage.compressed_bytes).toFixed(1)}×`:'';
  root.insertAdjacentHTML('beforeend',`<div class="metrics">
    ${metric('bolt','过去 24 小时写入',num(data.per24h)+'<small>条</small>',`平均每小时 ${num(Math.round(data.per24h/24))} 条`)}
    ${metric('database','数据源在线',`${data.online}<small>/ ${data.source_count}</small>`,'最近 15 分钟内收到数据')}
    ${metric('alert','错误日志',`<span class="${data.errors24h?'danger-text':''}">${num(data.errors24h)}</span>`,'<a href="logs.html?levels=ERROR,FATAL&range=24h">查看错误日志 →</a>')}
    ${metric('box','存储用量',bytes(data.usage.compressed_bytes),[ratio,cost].filter(Boolean).join(' · '))}
   </div>
   <div class="cols-2">
    <section class="panel"><div class="panel__head"><div><h2>每小时写入量</h2><p>过去 24 小时，每小时一个数据点</p></div>
     <button type="button" class="icon-btn" id="refresh" aria-label="刷新概览">${ico('replay')}</button></div><div class="panel__body" id="hourly"></div></section>
    <section class="panel"><div class="panel__head"><h2>数据源状态</h2>${can('ingest_config')?'<a href="sources.html" class="btn btn--link">全部</a>':''}</div>
     ${data.sources.length?data.sources.map(s=>`<a class="source-row" href="logs.html?service=${encodeURIComponent(s.service)}&source=${encodeURIComponent(s.id)}"><span><strong>${esc(s.name)}</strong><small title="${stamp(s.last_seen_at)}">${esc(s.service)} · ${ago(s.last_seen_at)}</small></span>${s.token_status==='active'?status(s.status):'<span class="badge badge--danger">密钥失效</span>'}</a>`).join(''):`<div class="panel__body"><p class="muted">当前日志通过独立写入密钥接入。</p>${can('ingest_config')?add:''}</div>`}
    </section>
   </div>`);
  plot($('#hourly'),data.trend,'rows',n=>num(Math.round(n))+' 条');
  $('#refresh').onclick=()=>mount(root).catch(err=>loadError(root,err,()=>location.reload()));
  if(data.audit?.length){
    root.insertAdjacentHTML('beforeend',`<section class="panel"><div class="panel__head"><h2>最近审计</h2><a class="btn btn--link" href="compliance.html#audit">查看全部</a></div>
    ${table(['时间','操作','对象','操作人'],data.audit.map(row=>`<tr><td class="mono nowrap">${stamp(row.ts)}</td><td><span class="badge">${esc(actionName(row.type))}</span></td><td>${esc(objectName(row))}</td><td>${esc(actorName(row))}</td></tr>`).join(''))}</section>`);
  }
}
