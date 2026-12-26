import { $, $$, api, session, esc, ico, num, stamp, ago, status, pageHead, empty, table, busy, pages, toast,
  dialog, lock, confirmAction, copyText, onForm, alertBox, task, info, codeBlock, bindCopy, revealKey, shellQuote } from './ui.js';

import {ingest,uploadFile} from './upload.js';
import {failureRate,failureSamples} from './failure-samples.js';

const scenarios=[
  ['http','terminal','HTTP / curl','发送 JSON 日志，最快开始'],
  ['server','database','服务器','用 Vector 采集文件'],
  ['docker','box','Docker','采集容器标准输出'],
  ['k8s','layers','Kubernetes','部署采集 DaemonSet'],
  ['otel','bolt','OpenTelemetry','OTLP / HTTP 导出器'],
  ['loki','cloud','Loki / Fluent Bit','转发已有日志流'],
  ['bulk','replay','Elasticsearch Bulk','兼容批量写入接口'],
  ['syslog','cpu','Syslog','UDP、TCP 或 TLS 监听'],
  ['file','external','文件上传','导入 NDJSON 或文本'],
  ['cloudwatch','cloud','CloudWatch','通过 Lambda 转发'],
  ['worker','bolt','边缘函数','Cloudflare Tail Worker'],
  ['browser','external','浏览器 SDK','按来源限制网页写入']
];
const scenarioName=id=>scenarios.find(s=>s[0]===id)?.[2] || id;
const ownZone=Intl.DateTimeFormat().resolvedOptions().timeZone||'UTC';
const timezoneField=value=>`<label class="field">默认时区<input name="timezone" class="input mono" value="${esc(value||'UTC')}" maxlength="128" list="source-zones" required autocomplete="off">
  <datalist id="source-zones">${[...new Set(['UTC',ownZone,'Asia/Shanghai','Asia/Singapore','Asia/Tokyo','Europe/London','America/New_York','America/Los_Angeles'])].map(zone=>`<option value="${zone}"></option>`).join('')}</datalist>
  <span class="field__hint">仅用于没有时区的时间戳。请填日志所在服务器的时区；服务器和容器多为 UTC，你的浏览器是 ${esc(ownZone)}。</span></label>`;

function editTimezone(source,reload){
  const d=dialog({title:'设置数据源时区',desc:source.name+' · 只影响之后写入的日志，已有日志时间保持不变。',
    body:`<form>${timezoneField(source.timezone)}${alertBox}<div class="modal__foot"><button class="btn btn--ghost" type="button" data-close>取消</button>
      <button type="submit" class="btn btn--primary">保存时区</button></div></form>`});
  onForm($('form',d),async data=>{
    await api('sources/'+source.id+'/timezone','PUT',{timezone:data.timezone.trim(),previous:source.timezone});
    d.finish();toast('已更新默认时区');await reload(true);
  });
}

function reconnect(source,reload) {
  const d=dialog({title:'重新接入',desc:'「'+source.name+'」的写入密钥已失效。',
    body:`<form><p>将为 <strong>${esc(source.service)}</strong> 创建新的写入密钥，沿用之前的来源限制与请求上限。旧密钥继续失效。请将新密钥更新到采集端。</p>
      ${source.origin?`<p>仅允许来自 <span class="mono">${esc(source.origin)}</span> 的浏览器写入。</p>`:''}
      ${alertBox}<div class="modal__foot"><button data-close class="btn btn--ghost" type="button">取消</button>
      <button type="submit" class="btn btn--primary">生成写入密钥</button></div></form>`});
  onForm($('form',d),async()=>{
    lock(d);
    let issued;
    try{issued=await api('sources/'+source.id+'/reissue','POST',{confirm:true});}
    catch(err){lock(d,false);throw err;}
    d.finish();revealKey(issued.secret,'请更新采集端密钥');await reload(true);
  });
}
// The archives the server offers; the other commands fetch theirs themselves.
const packages={cloudwatch:'cairn-cloudwatch.zip',worker:'cairn-worker.tar.gz'};
// Receiving syslog is set up on the server, which only its operator can do.
const offered=()=>scenarios.filter(([id])=>id!=='syslog'||session.tenant_id==='tenant_default');
function guideLink(id,label='接入指南'){
  if(!scenarios.some(([key])=>key===id))return '';
  return `<a class="btn btn--link btn--sm" data-guide href="/console/guide/connect-${id}.html" target="_blank" rel="noopener noreferrer" aria-label="${esc(label)} · ${esc(scenarioName(id))}（新窗口）">${esc(label)} ${ico('external')}</a>`;
}
const example=service=>JSON.stringify({service,level:'INFO',message:'Hello from Cairn',attributes:{test:true}});
function instructions(source,token) {
  const {service,scenario}=source;
  const origin=session.public_url||location.origin;
  const quote=shellQuote;
  const env=`export CAIRN_URL=${quote(origin)}\nexport CAIRN_SERVICE='${service}'\nexport CAIRN_WRITE_TOKEN='${token}'`;
  const files=origin+'/console/downloads/';
  const vector='curl -fsSL "$CAIRN_URL/console/downloads/cairn-vector.tar.gz" | tar -xz';
  const notes='采集端需要能访问上面的 HTTPS 地址，命令会先下载采集配置到当前目录。';
  const headers=`  -H 'Authorization: Bearer ${token}' \\\n  -H 'Content-Type: application/x-ndjson'`;
  switch(scenario) {
    case 'server':return ['Vector · Linux',`${env}\nexport CAIRN_LOG_PATH='/var/log/myapp/*.log'\n${vector}\nsudo --preserve-env=CAIRN_URL,CAIRN_SERVICE,CAIRN_WRITE_TOKEN,CAIRN_LOG_PATH ./cairn-vector/install.sh`,notes+' 请先替换日志路径，在带 systemd 的 Linux 主机运行。'];
    case 'docker':return ['Docker Compose',`${env}\n${vector}\ndocker compose -f cairn-vector/compose.yaml up -d`,notes+' 容器不能使用宿主机的 127.0.0.1。请为要采集的容器添加 cairn.collect=true 标签。仅在受信任的主机上挂载 Docker 套接字。'];
    case 'k8s':return ['Kubernetes · Helm',`kubectl create secret generic cairn-write --from-literal=token='${token}'\nhelm upgrade --install cairn-agent ${quote(files+'cairn-agent.tgz')} \\\n  --set-string endpoint=${quote(origin)} --set-string service='${service}' \\\n  --set-string existingSecret=cairn-write`,'集群需要能访问上面的 HTTPS 地址，Helm 会直接从这里下载 Chart。请先确认集群和命名空间，并给需要采集的 Pod 添加 cairn.collect=true 标签。'];
    case 'otel':return ['OpenTelemetry · 环境变量',`export OTEL_SERVICE_NAME='${service}'\nexport OTEL_LOGS_EXPORTER=otlp\nexport OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/protobuf\nexport OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=${quote(origin+'/v1/logs')}\nexport OTEL_EXPORTER_OTLP_LOGS_HEADERS='Authorization=Bearer%20${token}'`,'配置支持 OTLP 的应用进程，在加载环境变量后重新启动应用并输出一条日志。'];
    case 'loki':return ['Loki · clients',`clients:\n  - url: ${JSON.stringify(origin+'/loki/api/v1/push')}\n    bearer_token: "${token}"\n    external_labels:\n      service: "${service}"`,'使用 Loki push 地址与 Bearer 认证。Fluent Bit 可通过 HTTP 输出发送 JSON Lines 到 /ingest/ndjson。'];
    case 'bulk':return ['Bulk · curl',`curl -fsS -X POST ${quote(origin+'/_bulk')} \\\n${headers} \\\n  --data-binary @- <<'EOF'\n{"create":{}}\n${example(service)}\nEOF`,'批量写入时，每条日志前需有一行 create 或 index 操作。'];
    case 'syslog':return ['Cairn · 环境变量',`export CAIRN_SYSLOG_TOKEN='${token}'\nexport CAIRN_SYSLOG_TCP=5514`,'在服务端配置并重启 Cairn，向 TCP 5514 发送 Syslog。对外监听时请配置 syslog_peers 并使用 TLS。'];
    case 'cloudwatch':return ['AWS Lambda · 运行环境',`CAIRN_URL=${origin}\nCAIRN_SERVICE=${service}\nCAIRN_WRITE_TOKEN=${token}`,'下载部署包并原样上传到 Node.js 运行时的 Lambda 函数，入口填写 aws.handler，再配置下面的环境变量。请保护密钥，并给业务日志组添加订阅。不要订阅转发函数自己的日志。'];
    case 'worker':return ['Cloudflare Tail Worker · 变量和机密',`CAIRN_URL=${origin}\nCAIRN_SERVICE=${service}\nCAIRN_WRITE_TOKEN=${token}`,'下载并解压，以 cloudflare.mjs 为入口部署为 Tail Worker，forward.mjs 放在同一目录。把写入密钥存为机密，并在业务 Worker 中配置 tail_consumers。'];
    case 'browser':return ['浏览器 SDK · JavaScript',`import {createLogger} from '@cairn/browser';\nconst log = createLogger({\n  endpoint: ${JSON.stringify(origin)},\n  token: '${token}',\n  service: '${service}'\n});\nlog.log('Hello from the browser');\nawait log.flush();`,`先在网页项目中运行 npm install ${files}cairn-browser.tgz 安装 SDK，再加入下面的代码。请从 ${source.origin} 执行代码，只使用此浏览器密钥。网页访客可以看到密钥，它仅可向指定服务写入。`];
    case 'file':if(session.tenant_id!=='tenant_default')return ['NDJSON · 示例文件',example(service),'下一步在此浏览器选择文件上传，支持 32 MiB 以内的 NDJSON 或文本。更大的文件请分成多个，或用 HTTP 方式分批发送。'];
      return ['Cairn CLI',`${env}\n./cairn upload -service "$CAIRN_SERVICE" ./logs.ndjson`,'下一步可在本机浏览器直接上传。大文件、压缩文件和 Parquet 请使用随 Cairn 安装包提供的 CLI。可将文件路径替换为 s3://桶名/导入前缀/ 并加 -dry-run 预估导入量。'];
    default:return ['HTTP NDJSON · curl',`curl -fsS ${quote(origin+'/ingest/ndjson')} \\\n${headers} \\\n  --data-binary '${example(service)}'`,'在终端执行下面的命令，或在下一步从此浏览器发送测试日志。'];
  }
}

function uploadPanel(askKey=false) {
  return `<form class="flow" id="upload">
    ${askKey?'<label class="field">该数据源的写入密钥<input class="input" type="password" name="token" required autocomplete="off" placeholder="cairn_w_…"></label>':''}
    <label class="field">导入本地文件<input type="file" class="input" required name="file" accept=".ndjson,.jsonl,.txt,.log"></label>
    <label class="field">每行格式<select class="select" name="format"><option value="ndjson">JSON 对象（NDJSON）</option><option value="text">原始文本（自动识别）</option></select></label>
    <small class="muted">支持 32 MiB 以内的 UTF-8 文件。超过 512 KiB 的原文或属性将截断。早于保留期的日志会跳过，不计用量。分批提交，出错时已提交的数据会保留。</small>
    <div class="actions-row"><button type="submit" class="btn btn--primary">开始导入</button><span role="status"></span></div>${alertBox}
  </form>`;
}
function uploadSummary({accepted,duplicates,truncated,expired}) {
  return `写入 ${num(accepted)} 条，重复 ${num(duplicates)} 条`+(truncated?`，其中 ${num(truncated)} 条含截断字段`:'')+
    (expired?`，另有 ${num(expired)} 条早于保留期，没有导入`:'');
}
function bindUpload(d,source,token,onDone) {
  const form=$('#upload',d);
  const progress=$('[role=status]',form);
  const ctl=new AbortController();
  d.addEventListener('close',()=>ctl.abort(),{once:true});
  onForm(form,async data=>{
    const file=data.file, key=token||data.token.trim();
    progress.textContent='读取文件…';
    let confirmed=false;
    const result=await uploadFile(file,data.format,source.service,key,ctl.signal,(accepted,duplicates,truncated,expired)=>{
      confirmed=true;
      progress.textContent=uploadSummary({accepted,duplicates,truncated,expired});
    },source.id).catch(err=>{if(!confirmed)progress.textContent='';throw err;});
    if(d.open){form.reset();onDone(result);}
  });
}

function wizard(reload){
  const d=dialog({title:'添加数据源',wide:true,body:'<ol class="wizard-steps"></ol><section class="flow" id="step"></section>'});
  const pane=$('#step',d),steps=$('.wizard-steps',d);
  let scenario='http', source, token='', timer;
  const ctrl=new AbortController();
  const cancel=()=>{clearTimeout(timer);ctrl.abort();token='';};
  d.onclose=()=>{window.removeEventListener('pagehide',cancel);cancel();if(source)reload(true);};
  window.addEventListener('pagehide',cancel,{once:true});
  function step(n,html) {
    steps.innerHTML=['接入方式','配置','复制命令','验证'].map((text,i)=>`<li class="${i<n?'is-done':i===n?'is-active':''}" ${i===n?'aria-current="step"':''}><span class="n">${i<n?'✓':i+1}</span>${text}</li>`).join('');
    pane.innerHTML=html;
    $('.modal__panel',d).scrollTop=0;
    $('input,button[aria-pressed=true],button',pane)?.focus({preventScroll:true});
  }
  function choose(){
    step(0,`<div class="scenario-grid">${offered().map(([id,icon,title,hint])=>`<button class="scenario" data-id="${id}" aria-pressed="${scenario===id}"><strong>${ico(icon)}${title}</strong><span>${hint}</span></button>`).join('')}</div>
    <div class="modal__foot"><span id="scenario-help">${guideLink(scenario)}</span><button data-close class="btn btn--ghost">取消</button><button class="btn btn--primary" id="next">下一步 ${ico('arrow')}</button></div>`);
    $$('.scenario',d).forEach(b=>b.onclick=()=>{
      scenario=b.dataset.id;
      $('#scenario-help',pane).innerHTML=guideLink(scenario);
      $$('.scenario',d).forEach(other=>other.setAttribute('aria-pressed',String(other===b)));
    });
    $('#next',d).onclick=configure;
  }
  const config={name:'',service:'',env:/^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$/.test(session.environment)?session.environment:'production'};
  function configure(){
    const pattern='[A-Za-z0-9][A-Za-z0-9_.\\-]{0,99}';
    step(1,`<form><div class="actions-row"><h4>${scenarioName(scenario)}</h4>${guideLink(scenario)}</div>
      <label class="field">数据源名称<input class="input" name="name" required maxlength="90" value="${esc(config.name)}" placeholder="支付服务 · 生产环境"></label>
      <div class="two-fields"><label class="field">Service<input class="input mono" name="service" placeholder="payments" value="${esc(config.service)}" pattern="${pattern}" required></label>
      <label class="field">环境<input class="input mono" name="env" value="${esc(config.env)}" pattern="${pattern}" required></label></div>
      ${scenario==='browser'?`<label class="field">允许的网页来源<input class="input mono" type="url" name="origin" placeholder="https://shop.example.com" required value="${esc(config.origin)}"><span class="field__hint">仅填写协议、域名与端口。请分配独立服务，每分钟最多 60 次请求。</span></label>`:''}
      <small class="muted">Service 和环境以字母或数字开头，可包含点、下划线和连字符。生成的密钥只能向此服务写入。</small>
      ${timezoneField(config.timezone)}
      ${alertBox}<div class="modal__foot"><button type="button" class="btn btn--ghost" id="back">上一步</button><button type="submit" class="btn btn--primary">创建并生成命令</button></div></form>`);
    $('#back',d).onclick=()=>{Object.assign(config,Object.fromEntries(new FormData($('form',d))));choose();};
    onForm($('form',d),async values=>{
      if(scenario==='browser'){
        const url=new URL(values.origin);
        if(url.pathname!=='/'||url.username||url.password||url.hash||url.search||url.hostname.includes('*')||
           (url.protocol!=='https:'&&!(url.protocol==='http:'&&['127.0.0.1','localhost','[::1]'].includes(url.hostname))))throw new Error('请填写准确的 HTTPS 来源，例如 https://shop.example.com。');
        values.origin=url.origin;
      }
      lock(d);$('#back',d).disabled=true;
      try { ({source,token}=await api('sources','POST',{scenario,...values})); }
      catch(err){lock(d,false);$('#back',d).disabled=false;throw err;}
      command();
    });
  }
  function command(){
    const [label,code,note]=instructions(source,token);
    step(2,`${info('此命令包含一次性写入密钥。请私下保存，离开本步骤后只能轮换密钥。',true)}
     <div class="flow"><small>${esc(note)}</small><div>${packages[scenario]?`<a class="btn btn--secondary btn--sm" href="/console/downloads/${packages[scenario]}" download>下载 ${packages[scenario]}</a>`:''}${guideLink(scenario,'查看配置和排查步骤')}</div></div>${codeBlock(label,code)}
     <div class="actions-row"><button class="btn btn--link" id="copy-token">${ico('copy')}仅复制密钥</button><button class="btn btn--link" id="copy-prompt">复制给 AI 的接入说明</button></div>
     <label class="check-row"><input type="checkbox">我已将写入密钥保存到安全的位置</label>
     <div class="modal__foot"><button id="verify" class="btn btn--primary" disabled>验证接入 ${ico('arrow')}</button></div>`);
    bindCopy(d);
    $('#copy-token',d).onclick=e=>copyText(token,e.currentTarget);
    $('#copy-prompt',d).onclick=e=>copyText(`请用 ${scenarioName(scenario)} 将服务 ${source.service} 的日志发送到 ${session.public_url||location.origin}。请查阅 ${session.public_url||location.origin}/console/guide/connect-${scenario}.html。${scenario==='browser'?'只在 '+source.origin+' 使用浏览器专用密钥。':'从环境变量 CAIRN_WRITE_TOKEN 读取写入密钥。'}禁止打印密钥。核对采集范围和目标环境，配置适用的缓冲与重试，先从实际来源发送一条带 test 标记的日志并确认接收。`,e.currentTarget);
    const verify=$('#verify',d);
    $('input',pane).onchange=e=>{verify.disabled=!e.target.checked;};
    verify.onclick=()=>{if($('input',pane).checked){lock(d,false);wait();}};
  }
  function wait(){
    step(3,`<div class="waiting" role="status">${ico('clock')}<h4>等待第一条日志</h4><p class="muted" id="poll">正在检查接收状态…</p></div>
      ${scenario==='file'?uploadPanel():scenario==='browser'?`<p class="muted">请在 ${esc(source.origin)} 运行上一步的 SDK 代码，然后返回此处查看结果。</p>`:`<p class="muted">也可从此浏览器向 <strong>${esc(source.service)}</strong> 写入一条真实的 HTTP 测试日志，验证地址和密钥。</p>`}
      <div>${guideLink(scenario,'从实际来源验证')}</div>
      <div id="test-error" class="error-note" role="alert" hidden></div>
      <div class="modal__foot"><button data-close class="btn btn--ghost">稍后验证</button>${(scenario==='file'||scenario==='browser')?'':'<button class="btn btn--primary" id="test">发送测试日志</button>'}</div>`);
    let start=Date.now();
    const uploading=()=>!!$('#upload button[aria-busy=true]',d);
    let lastError='',summary='';
    const tick=async()=>{
      if(!d.open||ctrl.signal.aborted)return;
      const elapsed=Math.floor((Date.now()-start)/1000);
      const failedUpload=$('#upload [role=alert]:not([hidden])',d);
      if(failedUpload){
        $('#poll',d).textContent='请先处理下方的文件导入错误。';
        timer=setTimeout(tick,2000);
        return;
      }
      if(elapsed>=120){
        if(uploading()){timer=setTimeout(tick,2000);return;}
        $('.waiting',d).outerHTML=`<div class="waiting is-bad"><h4>暂未收到日志</h4><ul class="checklist"><li>检查地址和端口是否可达，防火墙是否放行。</li><li>确认 Bearer 密钥和 Service 匹配。</li><li>校准发送端时钟，历史日志请用文件导入。</li></ul><button id="retry" class="btn btn--secondary">继续检查</button></div>`;
        $('#retry',d).onclick=wait;
        return;
      }
      let result;
      try{result=await api('sources/'+source.id+'/first-log','GET',undefined,ctrl.signal);lastError='';}
      catch(err){if(ctrl.signal.aborted)return;lastError=err.message;}
      if(!d.open)return;
      if(result?.received&&!uploading()&&!$('#upload [role=alert]:not([hidden])',d)){
        const query=new URLSearchParams({service:source.service,source:source.id,range:'24h'});
        const at=Date.parse(result.sample?.timestamp);
        if(Number.isFinite(at)&&(at<Date.now()-86400000||at>=Date.now())){
          query.set('from',new Date(at-3600000).toISOString());
          query.set('to',new Date(at+3600000).toISOString());
        }
        step(3,`<div class="waiting is-ok" role="status">${ico('check')}<h4>已收到第一条日志</h4><small>${stamp(result.received_at)} · ${esc(source.service)}</small></div>
        ${summary}${at>Date.now()+1800000?info('这条日志的时间比现在晚半小时以上，按「最近」的范围搜索时看不到。时间没写时区时，请关闭后在列表中点时区，改为服务器所在的时区；否则请检查服务器时钟。',true):''}
        ${result.sample?codeBlock('message',result.sample.message,false):''}
        <div class="modal__foot"><button data-close class="btn btn--ghost">完成</button><a class="btn btn--primary" href="logs.html?${esc(query.toString())}">查看日志 ${ico('arrow')}</a></div>`);
        token='';return;
      }
      $('#poll',d).textContent=(lastError||'每 2 秒检查一次')+' · '+elapsed+' / 120 秒';
      timer=setTimeout(tick,2000);
    };
    if(scenario==='file'){
      bindUpload(d,source,token,r=>{start=Date.now();summary=info(uploadSummary(r),!!(r.truncated||r.expired));});
    }else if(scenario!=='browser'){
      $('#test',d).onclick=e=>task(e.currentTarget,$('#test-error',d),async()=>{
        await ingest(token,source.service,example(source.service),'ndjson','',ctrl.signal,1,source.id);
        const b=$('#test',d);
        if(b){b.textContent='已发送';b.hidden=true;}
      });
    }
    tick();
  }
  choose();
}

// Logs can arrive without a source: through a write key of their own.
async function noSources(add){
  const {services}=await api('services');
  if(!services.length)return empty('还没有数据源','连接采集器、直接发送 HTTP 请求，或上传现有的日志文件。',add);
  const names=services.slice(0,3).join('、')+(services.length>3?` 等 ${services.length} 个服务的`:' 的');
  return empty('日志没有经过数据源',`已有 ${names}日志，来自独立的写入密钥或已删除的数据源。添加数据源后，可以在这里查看写入状态和解析失败率。`,
    `<div class="actions-row">${add}<a class="btn btn--secondary" href="logs.html">查看日志</a><a class="btn btn--secondary" href="keys.html">查看写入密钥</a></div>`);
}

export async function mount(root){
  const add=`<button class="btn btn--primary" data-add>${ico('bolt')}添加数据源</button>`;
  root.innerHTML=pageHead('数据源','为每个服务生成独立的接入配置，查看最近 24 小时的写入状态。',add)+
   `<section class="panel"><div class="panel__head"><h2>已接入的数据源</h2><button class="icon-btn" id="refresh" aria-label="刷新数据源">${ico('replay')}</button></div><div id="sources">${busy()}</div></section>`;
  const reload=pages($('#sources'),async cursor=>{
    const {items,next_cursor}=await api('sources?cursor='+encodeURIComponent(cursor));
    return {next_cursor,html:items.length?table(['名称 / 环境','场景','Service','最近收到','24h 写入','解析失败','状态','操作'],items.map((s,i)=>`<tr data-row="${i}">
      <td><span class="cell-main">${esc(s.name)}</span><span class="cell-sub">${esc(s.env)}</span></td>
      <td>${guideLink(s.scenario,scenarioName(s.scenario))}</td>
      <td><span class="mono">${esc(s.service)}</span><br><button type="button" class="btn btn--link btn--sm" data-zone aria-label="设置 ${esc(s.name)} 的默认时区，当前 ${esc(s.timezone)}">${esc(s.timezone)}</button></td>
      <td class="nowrap" title="${stamp(s.last_seen_at)}">${ago(s.last_seen_at)}</td>
      <td class="num">${num(s.per24h)}</td>
      <td class="num">${failureRate(s)}</td>
      <td>${s.token_status==='active'?status(s.status):'<span class="danger-text">密钥失效</span><br><button class="btn btn--link btn--sm" data-reconnect>重新接入</button>'}</td>
      <td class="actions"><a class="btn btn--link" data-logs href="logs.html?service=${encodeURIComponent(s.service)}&source=${encodeURIComponent(s.id)}&range=24h">看日志</a>${s.scenario==='browser'||s.token_status!=='active'?'':'<button class="btn btn--link" data-upload>上传</button>'}<button class="btn btn--link is-danger" data-remove>删除</button></td>
      </tr>`).join('')):await noSources(add),bind:container=>{
        $$('[data-row]',container).forEach(row=>{
          const s=items[+row.dataset.row];
          const failures=$('[data-failures]',row);
          if(failures)failures.onclick=()=>failureSamples('sources',s);
          $('[data-zone]',row).onclick=()=>editTimezone(s,reload);
          const reconnectBtn=$('[data-reconnect]',row);
          if(reconnectBtn)reconnectBtn.onclick=()=>reconnect(s,reload);
          $('[data-remove]',row).onclick=e=>task(e.currentTarget,null,async()=>{
            if(await confirmAction('删除数据源？',`将吊销「${s.name}」绑定的所有写入密钥，并停用其专属解析规则。历史日志会保留。`,'删除并吊销')){
              await api('sources/'+s.id,'DELETE',{confirm:true});toast('已删除数据源');await reload(true);
            }
          });
          const upload=$('[data-upload]',row);
          if(upload)upload.onclick=()=>{
            const d=dialog({title:'上传历史日志',desc:'写入 '+s.service+' · '+s.name,body:uploadPanel(true)});
            bindUpload(d,s,'',r=>{
              d.finish();
              const summary=uploadSummary(r);
              if(r.truncated||r.expired)dialog({title:r.expired?'导入完成，部分日志已跳过':'导入完成，部分字段已截断',
                body:info(summary+'。'+(r.truncated?'可在日志属性 cairn.truncated 中查看原始大小。':''),true)});
              else toast('导入完成','success',summary);
              reload(true);
            });
          };
        });
    }};
  });
  $('#refresh').onclick=()=>reload(true);
  root.addEventListener('click',e=>{if(e.target.closest('[data-add]'))wizard(reload);});
  if(new URLSearchParams(location.search).has('new')){
    history.replaceState(null,'',location.pathname);wizard(reload);
  }
  await reload();
}
