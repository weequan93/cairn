import { can, $, $$, api, esc, ico, num, stamp, bytes, dollars, pageHead, metric, plot, pairList, info, options, toast, task, onForm,
  confirmAction, alertBox, loadError, session } from './ui.js';

// An organisation on a plan can choose up to what the plan allows.
let most=0;
const daysInput=days=>`<input class="input" type="number" required value="${most?Math.min(days,most):days}" min="${most?1:0}" max="${most||36500}" aria-label="保留天数">`;
function overrideRow(service='',days=30){
  const row=document.createElement('div');
  row.className='override';
  row.innerHTML=`<input class="input mono" list="services" aria-label="覆盖服务" required placeholder="Service" value="${esc(service)}">${daysInput(days)}<span>天</span><button class="icon-btn" type="button" aria-label="移除覆盖">${ico('x')}</button>`;
  $('button',row).onclick=()=>{row.remove();$('#add-rule').focus();};
  $('#overrides').append(row);return row;
}
function policyEditor(policy,reload){
  for(const [service,days] of Object.entries(policy.overrides))overrideRow(service,days);
  $('#add-rule').onclick=()=>$('input',overrideRow('',policy.default_days||30)).focus();
  const form=$('#policy');
  const snapshot=()=>JSON.stringify($$('input',form).map(field=>field.value));
  onForm(form,async()=>{
    const submitted=snapshot();
    const ensureCurrent=()=>{
      if(!form.isConnected||submitted!==snapshot())throw new Error('留存策略已修改，请重新预估影响范围。');
    };
    const cfg={default_days:Number($('#default input').value),overrides:Object.create(null)};
    for(const row of $$('#overrides .override')){
      const [name,days]=$$('input',row);
      const service=name.value.trim();
      if(!service)throw new Error('请指定要覆盖的服务名称。');
      if(Object.hasOwn(cfg.overrides,service))throw new Error('同一服务只能设置一条规则。');
      cfg.overrides[service]=Number(days.value);
    }
    const estimate=await api('retention?dry_run=true','PUT',cfg);
    ensureCurrent();
    const {partitions,files,bytes:total,estimate_token}=estimate;
    const duration=days=>days?days+' 天':'永久';
    const changes=Object.entries(cfg.overrides).map(([name,days])=>`${name} 保留 ${duration(days)}`);
    for(const service of Object.keys(policy.overrides)){
      if(!Object.hasOwn(cfg.overrides,service))changes.push(service+' 恢复默认保留期');
    }
    const details=changes.length?changes.join('，')+'。':'';
    const summary=`默认保留期为${duration(cfg.default_days)}。${details}将删除 ${num(partitions)} 个分区、${num(files)} 个文件（${bytes(total)}）。以后到期的数据也会自动删除，此操作不可撤销。`;
    if(!await confirmAction('应用新的留存策略？',summary,files?'应用并删除':'应用留存策略',!!files))return;
    ensureCurrent();
    await api('retention','PUT',{...cfg,confirm:true,estimate_token});
    toast('留存策略已更新');await reload();
  });
}

export async function mount(root){
  // Disk and archive details describe the host, so only the platform administrator loads them.
  const platform=Boolean(session.platform_admin);
  const manage=can('data_policy');
  const [usage,{services},policy,storage={}]=await Promise.all([api('usage'),api('services'),manage?api('retention'):null,platform?api('storage'):undefined]);
  most=policy?.max_days||0;
  const local=storage.type==='local';
  const reload=()=>mount(root).catch(e=>loadError(root,e,reload));
  const connected=ok=>`<span class="status status--${ok?'ok':'warn'}">${ok?(local?'可写入':'已连接'):'请检查连接'}</span>`;
  const ratio=usage.compressed_bytes?Number(usage.raw_bytes/usage.compressed_bytes).toFixed(2)+'×':'—';
  const backlog=storage.wal_bytes>=64*1024*1024||storage.pending_uploads>=100||!local&&!storage.connected&&storage.wal_count;
  const mirrorError=storage.wal_mirrored&&!storage.wal_mirror_ready;
  const volume=storage.volume;
  const lowSpace=volume&&volume.available_bytes/volume.total_bytes<.1;
  const diskMeter=volume?`<div class="volume-meter ${lowSpace?'low-space':''}">
    <label for="disk-usage">磁盘已用 <strong>${bytes(volume.used_bytes)} / ${bytes(volume.total_bytes)}</strong></label>
    <progress id="disk-usage" value="${volume.used_bytes}" max="${volume.total_bytes}"></progress>
    <span class="field__hint">所在卷可用 ${bytes(volume.available_bytes)}。已用空间包含其他应用的数据。</span></div>`:'';
  const labels={local:'本地磁盘',s3:'Amazon S3',r2:'Cloudflare R2',minio:'MinIO'};
  root.innerHTML=pageHead('存储与留存',`查看${platform?'存储状态和费用估算':'存储用量'}${manage?'，设置日志的自动清理时间。':'。'}`,`<button class="btn btn--secondary" id="refresh">${ico('replay')}刷新</button>`)+
   `<div class="metrics${platform?'':' metrics--three'}">
     ${metric('database','原始大小',bytes(usage.raw_bytes),num(usage.rows)+' 条可见日志')}
     ${metric('box','压缩后大小',bytes(usage.compressed_bytes),num(usage.files)+' 个 Parquet 文件及其大字段')}
     ${metric('layers','压缩比',ratio,'原始大小 ÷ 压缩后大小')}
     ${platform?metric('cloud','每月存储估算',usage.price_per_gb?esc(dollars(usage.estimated_monthly)):'—',usage.price_per_gb?'按当前存量估算':'请先设置单价'):''}
   </div>
   <div class="${platform?'cols-2':'flow'}">
    <section class="panel"><div class="panel__head"><div><h2>近 30 天的写入量</h2><p>按 24 小时汇总，含已过期和已删除的记录。</p></div>
     <select id="trend-type" aria-label="用量指标" class="select">${options([['compressed_bytes','压缩后大小'],['raw_bytes','原始大小'],['rows','日志条数']])}</select></div>
     <div class="panel__body" id="trend"></div></section>
    ${platform?`<section class="panel"><div class="panel__head"><h2>本地热存储</h2><span class="status status--${backlog||lowSpace||mirrorError?'warn':'ok'}">${mirrorError?'镜像不可用':lowSpace?'空间不足':backlog?'存在积压':'运行正常'}</span></div>
     <div class="panel__body">
     ${diskMeter}
     ${pairList([['实例目录',bytes(storage.disk_bytes)],['本地数据文件',bytes(storage.hot_bytes)],['WAL 积压',`${num(storage.wal_count)} 个批次 · ${bytes(storage.wal_bytes)}`],
        ...(storage.wal_mirrored?[['WAL 镜像',mirrorError?'请检查挂载和权限':'已启用']]:[]),
        ...(local?[['上传','仅本地模式']]:[['待上传文件',num(storage.pending_uploads)],['最近上传',stamp(storage.last_upload_at)],['本次启动后失败次数',num(storage.upload_failures)],['本地热窗口',storage.hot_minutes+' 分钟'],['缓存上限',storage.cache_mb+' MiB']])])}
      ${backlog?info('待处理数据较多，请检查网络、存储桶权限与可用磁盘空间。',true):''}
      ${mirrorError?info('无法确认镜像磁盘，新的写入暂时不能完成。请将原磁盘挂载回配置的目录。',true):''}
      ${lowSpace?info('可用空间不足 10%，请及时释放磁盘空间或扩容。',true):''}
     </div>
    </section>`:''}
   </div>
   <div class="${platform?'cols-even':'flow'}">
    ${platform?`<section class="panel"><div class="panel__head"><h2>存储连接</h2><div id="connection">${connected(storage.connected)}</div></div>
     <div class="panel__body">
      ${pairList([['类型',labels[storage.type]||storage.type],...(local?[['数据目录','实例本地目录']]:[['端点',storage.endpoint],['存储桶',storage.bucket],['前缀',storage.prefix],['区域',storage.region||'自动']])])}
      <p class="muted">对象存储通过实例配置启用。凭证由环境变量或文件注入，控制台不会保存凭证。</p>
      <div class="actions-row"><button id="test-storage" class="btn btn--secondary">${ico('bolt')}测试连接</button><span id="verified" role="status"></span></div>${alertBox}
     </div>
    </section>`:''}
    ${platform?`<section class="panel"><div class="panel__head"><h2>成本估算</h2></div>
     <form id="price" class="panel__body">
      <label class="field">存储单价（美元 / GB / 月）<input class="input" name="price" value="${usage.price_per_gb}" type="number" min="0" max="10000" step="any" required></label>
      <small class="muted">估算不含请求与流量费用。单价设为 0 时不显示估算金额。</small>
      ${alertBox}<div><button type="submit" class="btn btn--secondary">保存单价</button></div>
     </form>
    </section>`:''}
   </div>
   ${manage?`<section class="panel">
    <div class="panel__head"><div><h2>留存策略</h2><p>${most?`当前套餐可设 1 到 ${most} 天。设为 ${most} 天时，升级套餐后会自动延长。`:'0 天表示永久保留。'}按服务指定的规则优先，以完整的 UTC 小时分区为清理单位。</p></div>
     <button id="add-rule" type="button" class="btn btn--secondary btn--sm">添加服务覆盖</button></div>
    <form id="policy" class="panel__body">
     <label id="default" class="override"><strong>默认保留期</strong>${daysInput(policy.default_days)}<span>天</span></label>
     <datalist id="services">${options(services)}</datalist>
     <div id="overrides" class="flow compact"></div>
     ${alertBox}<div class="actions-row end"><small class="muted">更改前会预估影响范围。</small><button class="btn btn--primary" type="submit">预估并保存</button></div>
    </form>
   </section>`:''}`;
  $('#refresh').onclick=reload;
  const trend=$('#trend-type');
  trend.onchange=()=>plot($('#trend'),usage.trend,trend.value,trend.value==='rows'?n=>num(Math.round(n))+' 条':bytes,true);
  trend.onchange();
  if(platform)$('#test-storage').onclick=e=>task(e.currentTarget,$('[role=alert]',e.currentTarget.closest('.panel')),async()=>{
    $('#verified').textContent='正在验证…';
    try{
      await api('storage/test','POST',{});
      $('#connection').innerHTML=connected(true);
      $('#verified').textContent=local?'本地写入验证通过':'上传、读取与删除验证通过';
    }catch(err){
      if(local||err.code!=='DISK')$('#connection').innerHTML=connected(false);
      $('#verified').textContent=!local&&err.code==='DISK'?'未执行远端测试':'';
      throw err;
    }
  });
  if(platform)onForm($('#price'),async data=>{
    await api('storage/price','PUT',{price_per_gb:Number(data.price)});toast('存储单价已更新');
    await reload();
  });
  if(manage)policyEditor(policy,reload);
}
