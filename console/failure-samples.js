import { $, api, esc, num, stamp, dialog, busy, loadError, table, empty } from './ui.js';

export function failureRate(item) {
  if (!item.per24h) return '<span class="muted">—</span>';
  if (!item.failed24h) return '0%';
  const pct = item.parse_fail < 0.0001 ? '&lt;0.01' : (100*item.parse_fail).toFixed(2);
  return `<button class="btn btn--link danger-text" data-failures aria-label="${esc(item.name)} 解析失败 ${pct}%，查看示例">${pct}%</button>`;
}

export function failureSamples(kind,item) {
  const d=dialog({title:'解析失败示例',wide:true,desc:`${item.name} · 近 24 小时接收 ${num(item.per24h)} 条，失败 ${num(item.failed24h)} 条。`,body:busy()});
  const target=$('.dialog-content',d);
  const ctrl=new AbortController();
  d.onclose=()=>ctrl.abort();
  async function load() {
    target.innerHTML=busy();
    try {
      const {items}=await api(kind+'/'+item.id+'/failures','GET',undefined,ctrl.signal);
      if(!d.open)return;
      const filters=new URLSearchParams({service:item.service,range:'24h',parse_error:'true'});
      filters.set(kind==='sources'?'source':'parser',item.id);
      const link=`<a class="btn btn--secondary" href="logs.html?${esc(filters.toString())}">检索失败日志</a>`;
      target.innerHTML=items.length?
        `<p class="muted">以下为仍可查询的最近 5 条失败样本，按事件时间排序。长消息显示前 1 KiB。</p>`+
        table(['事件时间','原文预览','失败原因'],items.map(s=>`<tr><td>${stamp(s.timestamp)}<span class="cell-sub mono bounded">${esc(s.log_id)}</span></td>
          <td><span class="sample-fail" dir="auto">${esc(s.raw||'（空消息）')}</span></td><td>${esc(s.error||'未匹配')}</td></tr>`).join(''))+
        `<div class="modal__foot">${link}</div>`:
        empty('暂无可查看的失败样本','原始事件可能已删除或过期，接收时的统计仍会保留。',link,'filter');
    }catch(err){if(!ctrl.signal.aborted)loadError(target,err,load);}
  }
  load();
}
