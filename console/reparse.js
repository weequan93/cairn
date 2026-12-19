import { $, api, bytes, dialog, esc, empty, localTime, num, onForm, options, stamp, table, task, alertBox } from './ui.js';

export function reparse(parser, versions) {
  const end = new Date(Date.now() + 60000);
  const start = new Date(end.getTime() - 86400000);
  const d = dialog({
    title: '重新解析历史日志',
    desc: parser.name + ' · 仅使用绑定范围内可见的原文。保留已存日志，当前生效版本不变。',
    wide: true,
    body: `<form class="flow" id="reparse-form">
      <label class="field">解析版本<select class="select" name="version">${options(versions.map(v => [v.version, 'v'+v.version+' · '+stamp(v.created_at)]), parser.version)}</select></label>
      <div class="two-fields">
        <label class="field">开始时间<input class="input" type="datetime-local" name="from" value="${localTime(start)}" required></label>
        <label class="field">结束时间<input class="input" type="datetime-local" name="to" value="${localTime(end)}" required></label>
      </div>
      <span class="field__hint">使用本地时间，结束时刻不包含在内。单次最多 10 万条，扫描量和导出文件各限 64 MiB。</span>
      <div class="actions-row"><button class="btn btn--primary" type="submit">运行解析</button>
      <button class="btn btn--secondary" type="button" data-export disabled>导出 NDJSON</button></div>
      ${alertBox}
      <div class="flow" data-report aria-live="polite"></div>
    </form>`
  });
  const form = $('#reparse-form', d), report = $('[data-report]', d), download = $('[data-export]', d);
  const request = new AbortController();
  d.addEventListener('close', () => request.abort(), {once:true});
  const path = 'parsers/' + parser.id + '/reparse';
  let selected, run = 0;
  const reset = () => {
    ++run;
    download.disabled = true;
    selected = null;
    report.replaceChildren();
  };
  form.oninput = reset;
  onForm(form, async values => {
    reset();
    const seq = run;
    if (values.from >= values.to) throw new Error('开始时间必须早于结束时间。');
    const data = {version: Number(values.version), from: new Date(values.from).toISOString(), to: new Date(values.to).toISOString()};
    const r = await api(path, 'POST', data, request.signal);
    if (seq !== run || !d.open) return;
    if (!r.total) {
      report.innerHTML = empty('没有符合条件的日志', '请检查绑定范围或扩大时间范围。', '', 'filter');
      return;
    }
    selected = data;
    download.disabled = false;
    report.innerHTML = `<div class="flow compact"><strong>成功 ${num(r.passed)} / ${num(r.total)} 条</strong>
      <span class="muted">扫描 ${bytes(r.scanned_bytes)} · 预计导出 ${bytes(r.output_bytes)} · 预览 ${r.items.length} 条</span></div>` +
      table(['时间', '原文预览', '解析结果'], r.items.map(item =>
        `<tr><td>${stamp(item.timestamp)}</td><td><span class="sample-fail">${esc(item.message)}</span></td>
         <td><span class="sample-fail">${item.error?'<b>失败</b> '+esc(item.error):esc(item.fields_json)}</span></td></tr>`).join('')) +
      '<small class="muted">预览会缩短长字段。导出时会重新查询，文件包含当时可见的原文和失败原因，请妥善保管。</small>';
  });
  download.onclick = async () => {
    const data = selected;
    if (!data) return;
    await task(download, $('[role=alert]', d), async () => {
      const body = await api(path+'?format=ndjson', 'POST', data, request.signal);
      if (!d.open || selected !== data) return;
      const link = document.createElement('a');
      link.href = URL.createObjectURL(body);
      link.download = 'cairn-reparse-v'+data.version+'.ndjson';
      d.append(link);
      link.click();
      link.remove();
      setTimeout(() => URL.revokeObjectURL(link.href), 5000);
    });
    if (!selected) download.disabled = true;
  };
}
