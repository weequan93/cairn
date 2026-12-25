// Run after go build -o cairn . with playwright-core installed.
// Isolate the server and browser profile, never use an operator's data or keys.
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {once}=require('node:events');
const {createInterface}=require('node:readline');
const {randomBytes}=require('node:crypto');
const fs=require('node:fs/promises');
const os=require('node:os');
const path=require('node:path');
const {chromium,firefox,webkit}=require('playwright-core');

const root=path.resolve(__dirname,'../..');
const password=()=>randomBytes(18).toString('hex');
const admin=password(),viewer=password();
const images=process.env.CAIRN_SCREENSHOTS;
const browserName=process.env.UI_BROWSER||'chromium';
const executablePath=process.env.UI_EXECUTABLE || (browserName==='chromium'&&process.platform==='darwin'?'/Applications/Google Chrome.app/Contents/MacOS/Google Chrome':undefined);

async function suite(){
  const dir=await fs.mkdtemp(path.join(os.tmpdir(),'cairn-browser-'));
  const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!k.startsWith('CAIRN_')));
  const server=spawn(path.join(root,'cairn'),['-port','0','-data',dir],{env:{...env,CAIRN_ADMIN_PASSWORD:admin,CAIRN_VIEWER_PASSWORD:viewer,CAIRN_PROJECT:'Cairn',CAIRN_ENV:'local'}});
  let browser,page;
  const issues=[];
  const auditScript=process.env.CAIRN_A11Y?require('axe-core').source:null;
  let audits=0;
  const audit=async name=>{
    if(!auditScript)return;
    if(!await page.evaluate(()=>!!window.axe))await page.evaluate(auditScript);
    await page.evaluate(()=>document.fonts.ready);
    const failures=await page.evaluate(async()=>{
      const {violations}=await window.axe.run(document,{
        runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa','wcag22aa']},
        resultTypes:['violations']
      });
      return violations.map(({id,nodes})=>({
        id, count:nodes.length, target:nodes[0].target, summary:nodes[0].failureSummary
      }));
    });
    for(const bad of failures)issues.push(name+' '+JSON.stringify(bad));
    audits++;
  };
  const shot=async name=>{
    await audit(name);
    // Playwright injects an inline animation-sync stylesheet for WebKit
    // screenshots. Keep CSP enabled and measure layout in every engine.
    if(!images||browserName==='webkit')return;
    await fs.mkdir(images,{recursive:true});
    await page.evaluate(()=>document.fonts.ready);
    await page.waitForFunction(()=>!document.querySelector('dialog[open]:not(.is-open)')&&![...document.querySelectorAll('.loading')].some(n=>n.offsetWidth));
    await page.screenshot({path:path.join(images,name+'.png'),fullPage:true,caret:'initial'});
  };
  try{
    server.stderr.pipe(process.stderr);
    const lines=createInterface({input:server.stdout});
    const first=await Promise.race([once(lines,'line'),once(server,'exit').then(()=>{throw new Error('startup failed');})]);
    const origin='http://'+JSON.parse(first[0]).address;
    lines.close();
    browser=await ({chromium,firefox,webkit})[browserName].launch({executablePath,headless:true});
    const context=await browser.newContext({baseURL:origin,locale:'zh-CN',timezoneId:'Asia/Singapore',viewport:{width:1280,height:850},reducedMotion:'reduce'});
    await context.route('**/*',route=>{
      const url=route.request().url();
      if(url.startsWith(origin+'/')||url.startsWith('blob:')||url.startsWith('data:'))return route.continue();
      issues.push('Unexpected outbound request '+url);return route.abort();
    });
    await context.addInitScript(()=>document.addEventListener('securitypolicyviolation',e=>console.error('CSP violation '+e.effectiveDirective+' '+e.sourceFile+' '+e.lineNumber+' '+e.blockedURI)));
    // Keep copy tests inside this disposable profile.
    await context.addInitScript(()=>{
      Object.defineProperty(navigator,'clipboard',{value:{writeText:async value=>{ window.testCopy=value; }}});
    });
    page=await context.newPage();
    page.setDefaultTimeout(6500);
    const $=s=>page.locator(s);
    const click=s=>$(s).first().click();
    const visible=s=>$(s).first().waitFor({state:'visible'});
    const fill=(s,value)=>$(s).first().fill(value);
    const closed=()=>page.waitForFunction(()=>!document.querySelector('dialog[open]'));
    // A navigation can cancel an in-flight font request, particularly in
    // Firefox when Playwright routing disables the browser cache.
    const fontsReady=async()=>page.evaluate(async()=>{
      await Promise.all([document.fonts.load('16px Inter'),document.fonts.load('13px "JetBrains Mono"')]);
      await document.fonts.ready;
    });
    const goto=async(name,sel)=>{
      await fontsReady();
      await page.goto('/console/'+name+'.html');await visible(sel);await fontsReady();
    };
    const text=async(s,value)=>page.waitForFunction(([s,v])=>document.querySelector(s)?.textContent.includes(v),[s,value]);
    const login=async(user,pw)=>{
      await fill('[name=username]',user);await fill('[name=password]',pw);await click('#login button');await visible('.side-nav');
    };
    const fits=async name=>{
      const overflow=await page.evaluate(()=>{
        const candidates=[document.documentElement,...document.querySelectorAll('dialog[open] .modal__panel, .app__content, .page-head, .app__top')];
        return candidates.filter(e=>e.scrollWidth>e.clientWidth+2).map(e=>[e.className,e.clientWidth,e.scrollWidth]);
      });
      assert.deepEqual(overflow,[],name+' overflow '+JSON.stringify(overflow));
    };
    page.on('pageerror',e=>issues.push(e.stack));
    let interruptedPreview=false;
    page.on('console',m=>{
      if(interruptedPreview&&m.location().url.includes('retention?dry_run=true'))return;
      if(m.type()==='error'&&!m.text().includes('401 ('))issues.push(m.text()+' '+JSON.stringify(m.location()));
    });
    const write=async (token,rows)=>{
      const r=await fetch(origin+'/ingest/ndjson',{method:'POST',headers:{'content-type':'application/x-ndjson',authorization:'Bearer '+token},body:rows.map(row=>JSON.stringify(row)).join('\n')});
      const body=await r.json();
      assert.equal(r.status,200,JSON.stringify(body));
      assert.equal(body.accepted,rows.length,JSON.stringify(body));
    };
    const onboardingStart=performance.now();
    await page.goto('/');
    await visible('#login');
    await fits('login');await shot('login');
    await login('admin',admin);
    await visible('.onboard');await shot('onboarding');
    await click('.onboard a');
    await visible('.scenario-grid');
    await fits('wizard');await shot('wizard');
    const sources=await $('.scenario[data-id]').evaluateAll(nodes=>nodes.map(node=>node.dataset.id));
    assert.equal(new Set(sources).size,12);
    for(const id of sources){
      await click('.scenario[data-id="'+id+'"]');
      assert.equal(await $('#scenario-help a').getAttribute('href'),'/console/guide/connect-'+id+'.html');
      assert.equal(await $('.scenario[aria-pressed=true]').count(),1);
    }
    await click('[data-id=http]');await click('#next');
    await fill('#step [name=name]','支付服务');
    await fill('#step [name=service]','payments');
    await fill('#step [name=timezone]','Asia/Singapore');
    await click('#step button[type=submit]');
    await visible('#copy-token');await audit('credentials');
    const token=(await $('#step .code pre').textContent()).match(/cairn_w_[a-zA-Z0-9_-]+/)[0];
    const configGuide=await $('#step a[data-guide]').getAttribute('href');
    assert.equal(configGuide,'/console/guide/connect-http.html');
    await page.keyboard.press('Escape');
    assert.equal(await $('dialog[open]').count(),1);
    assert.equal(await $('#verify').isDisabled(),true);
    await click('.check-row input');await click('#verify');await click('#test');
    await text('.waiting','已收到第一条日志');
    console.log('First visit through confirmed ingestion (ms)', Math.round(performance.now()-onboardingStart));
    await click('#step [data-close]');await closed();await text('#sources','支付服务');
    await text('[data-zone]','Asia/Singapore');await click('[data-zone]');
    await fill('dialog [name=timezone]','Asia/Tokyo');await click('dialog [type=submit]');await closed();await text('[data-zone]','Asia/Tokyo');
    await click('[data-logs]');await visible('.log-row');
    assert.equal(await $('.filter-row input:first-child').inputValue(),'attributes.cairn.source_id');
    await goto('sources','[data-upload]');
    assert(!(await page.content()).includes(token));
    const attack='<img src=x onerror="window.unsafe=true"> timeout & "quoted"';
    const traceId="-order'9/结算:42";
    const rows=[
      {log_id:'failure',service:'payments',message:attack,level:'ERROR',trace_id:traceId,attributes:{user_id:'erase-me',html:attack,nested:{retry:true}}},
      {log_id:'context',service:'payments',message:'start '+('x'.repeat(6100))+' context-end',level:'INFO',trace_id:traceId},
      ...Array.from({length:65},(_,i)=>({log_id:'event-'+i,service:'payments',level:i%5?'INFO':'WARN',message:'request '+i+' completed'}))
    ];
    await write(token,rows);
    await click('[data-upload]');
    await fill('#upload [name=token]',token);
    await $('#upload [name=file]').setInputFiles({name:'events.ndjson',mimeType:'application/x-ndjson',buffer:Buffer.from('{"level":"DEBUG","message":"browser-upload","attributes":{"invoice":9223372036854775807}}\n')});
    await click('#upload [type=submit]');await closed();
    await text('#sources','69');
    console.log('PASS onboarding, single-use credentials, first log, historical upload');
    await goto('logs','.log-row');
    assert.equal(await $('.log-row').count(),50);
    await click('#levels [value=DEBUG]');await text('.query-stats','匹配 1 条');await click('.log-row');
    await text('.json-tree','9223372036854775807');
    assert.equal(await $('#trace-investigation').count(),0);
    await page.keyboard.press('Escape');await closed();
    await click('#clear');await visible('.log-row');
    await click('#levels [value=ERROR]');await click('#levels [value=WARN]');await click('#services [value=payments]');
    await text('.query-stats','匹配 14 条');
    await click('#ranges [value="15m"]');await text('.query-stats','匹配 14 条');
    await click('#save');await fill('dialog [name=name]','多选');await click('dialog [type=submit]');await closed();
    await click('#clear');await visible('.log-row');await click('.side-view >> nth=0');await text('.query-stats','匹配 14 条');
    await visible('.side-view[aria-current]');
    assert.equal(await $('#levels [aria-pressed=true]').count(),2);
    await click('#clear');await visible('.log-row');
    console.log('PASS source time zone, scoped links, exact 64-bit values, multiple filters and saved views');
    await click('.pager button:last-child');await page.waitForFunction(()=>document.querySelectorAll('.log-row').length===19);
    await click('.pager button:first-child');await page.waitForFunction(()=>document.querySelectorAll('.log-row').length===50);
    await page.keyboard.press('/');
    assert.equal(await page.evaluate(()=>document.activeElement.id),'log-q');
    await fill('#log-q','timeout');await click('#query button[type=submit]');
    await visible('.log-row mark');await shot('search');
    assert.equal(await $('.log-row').count(),1);
    assert.equal(await $('.log-row img').count(),0);
    await click('.log-row');await visible('#trace');await shot('details');
    assert.equal(await $('.json-tree img').count(),0);
    assert.equal(await page.evaluate(()=>window.unsafe),undefined);
    await click('#trace-investigation summary');
    const cli=$('#trace-investigation');
    const command=stage=>"CAIRN_URL='"+origin+"' python3 scripts/investigate.py"+(stage?' --stage '+stage:'')+" -- '-order'\\''9/结算:42'";
    assert.equal(await cli.locator('pre code').textContent(),command(''));
    assert.equal(await cli.locator('a').getAttribute('href'),'/console/guide/12-api.html#用本机模型排查一条-trace');
    assert(!(await cli.textContent()).includes(token));
    for(const stage of ['original','recovery','first-attempt','last-attempt','']){
      await cli.locator('select').selectOption(stage);
      assert.equal(await cli.locator('pre code').textContent(),command(stage));
    }
    await cli.locator('select').selectOption('recovery');
    await cli.locator('.copy-code').click();
    assert.equal(await page.evaluate(()=>window.testCopy),command('recovery'));
    await cli.locator('.copy-code').click();
    await cli.locator('select').selectOption('original');
    assert.equal(await cli.locator('.copy-code').textContent(),'复制');
    await cli.locator('.copy-code').click();
    assert.equal(await page.evaluate(()=>window.testCopy),command('original'));
    await cli.locator('select').selectOption('recovery');
    await fits('AI trace command desktop');await shot('trace-commands');
    await page.setViewportSize({width:375,height:812});await fits('AI trace command mobile');await shot('trace-commands-mobile');
    await page.setViewportSize({width:1280,height:850});
    await click('#trace');await visible('.trace-list .log-row');
    assert.equal(await $('.trace-list .log-row').count(),2);
    await click('.trace-list [aria-current=false]');await click('#payload');await text('.message-text','context-end');
    assert.equal(await cli.locator('select').inputValue(),'');
    assert.equal(await cli.locator('pre code').textContent(),command(''));
    console.log('PASS AI trace command, safe quoting, stages, local guide and clipboard');
    await page.keyboard.press('Escape');await closed();
    await click('#save');await fill('dialog [name=name]','超时');await click('dialog [type=submit]');await closed();
    await click('#clear');await visible('.log-row');await click('.side-view >> nth=0');await visible('.log-row mark');
    await click('#ask');await fill('dialog textarea','过去 24 小时 payments 错误 "timeout"');await click('dialog [type=submit]');await closed();await visible('.log-row mark');
    assert.equal(await $('#levels [aria-pressed=true]').getAttribute('value'),'ERROR');
    await click('#sql');await text('dialog pre','ORDER BY');await page.keyboard.press('Escape');await closed();
    await click('#clear');await visible('.log-row');await click('#add-filter');await fill('.filter-row input:first-child','user_id');await fill('.filter-row input:last-of-type','erase-me');
    await click('#query button[type=submit]');await text('.query-stats','匹配 1 条');
    await click('.hist button:last-child');await page.waitForFunction(()=>document.querySelector('#range').value==='custom');await visible('.log-row');
    console.log('PASS search, pagination, XSS escaping, trace, large payload, views, SQL and histogram');

    await goto('keys','#write [data-usage]');
    const takeKey=async()=>{
      await visible('dialog .secret-box span');
      const secret=await $('dialog .secret-box span').textContent();
      await page.keyboard.press('Escape');await visible('dialog .secret-box');
      assert.equal(await $('dialog .modal__foot button').isDisabled(),true);
      await click('dialog .check-row input');await click('dialog .modal__foot button');await closed();
      assert(!(await page.content()).includes(secret));
      assert(!(await page.evaluate(()=>JSON.stringify(localStorage))).includes(secret));
      return secret;
    };
    await click('[data-create=ai_read]');
    await fill('dialog [name=name]','排查助手');
    await click('dialog [name=services][value=payments]');await click('dialog [type=submit]');
    const key=await takeKey();assert.match(key,/^cairn_r_/);
    await text('#ai_read','最近 7 天');
    const queryAI=async secret=>fetch(origin+'/v1/query',{method:'POST',headers:{Authorization:'Bearer '+secret,'Content-Type':'application/json'},body:JSON.stringify({sql:'SELECT count(*) FROM logs',time_range:{from:new Date(Date.now()-3600000).toISOString(),to:new Date().toISOString()}})});
    const response=await queryAI(key);assert.equal(response.status,200,await response.text());
    await click('#ai_read [data-usage]');await text('dialog','127.0.0.1');
    await fill('#edit-rate input','45'); await click('#edit-rate button'); await closed();await text('#ai_read','45 次/分');
    await click('#ai_read [data-rotate]');await fill('dialog [name=hours]','0');await click('dialog [type=submit]');
    const replacement=await takeKey();assert.notEqual(replacement,key);
    assert((await queryAI(key)).status>=400);assert.equal((await queryAI(replacement)).status,200);
    await text('#ai_read','已过期');
    await click('#ai_read [data-revoke]');await click('[data-confirm]');await text('#ai_read','已吊销');
    assert((await queryAI(replacement)).status>=400);
    await click('#create-key');await visible('dialog [data-kind=human_read]');await audit('key-types');
    await click('dialog [data-kind=human_read]');await text('dialog','未脱敏');
    await fill('dialog [name=name]','值班排查');await click('dialog [name=services][value=payments]');await click('dialog [type=submit]');
    const person=await takeKey();assert.match(person,/^cairn_h_/);assert.equal((await queryAI(person)).status,200);
    await click('#human_read [data-revoke]');await click('[data-confirm]');await text('#human_read','已吊销');
    assert((await queryAI(person)).status>=400);
    console.log('PASS key creation, scoped AI and human queries, usage, rotation, revocation');
    const sdk=await fs.readFile(path.join(root,'sdk/browser/index.js'));
    const sample=require('node:http').createServer((req,res)=>{
      res.writeHead(200,{'Content-Type':req.url==='/cairn.js'?'text/javascript':'text/html'});
      res.end(req.url==='/cairn.js'?sdk:'<!doctype html><title>Browser integration</title>');
    });
    sample.listen(0,'127.0.0.1');await once(sample,'listening');
    const website='http://127.0.0.1:'+sample.address().port;
    const other=await browser.newContext();
    try{
      await click('[data-create=write]');
      await fill('dialog [name=name]','网页事件');
      await click('dialog [name=browser]');await fill('dialog [name=more]','checkout-browser');
      await fill('dialog [name=origins]',website);await click('dialog [type=submit]');
      const browserToken=await takeKey();assert.match(browserToken,/^cairn_b_/);
      const client=await other.newPage();
      await client.goto(website);
      const accepted=await client.evaluate(async([token,endpoint])=>{
        const {createLogger}=await import('/cairn.js');
        const logger=createLogger({token,endpoint,service:'checkout-browser'});
        const ok=logger.log('web payment received',{level:'INFO',fields:{action:'start',retry:false,details:{count:2}}});
        await logger.close();
        return ok&&!logger.log('closed');
      },[browserToken,origin]);
      assert(accepted);
      const r=await page.evaluate(async()=>{
        const session=await (await fetch('/api/v1/session')).json();
        const time=Date.now();
        return (await fetch('/api/v1/logs/search',{method:'POST',headers:{'Content-Type':'application/json','X-Cairn-CSRF':session.csrf},
          body:JSON.stringify({from:new Date(time-60000).toISOString(),to:new Date(time+60000).toISOString(),q:'web payment received',filters:[{field:'attributes.details.count',op:'=',value:'2'}]})})).json();
      });
      assert.equal(r.total,1,JSON.stringify(r));assert.equal(r.rows[0].service,'checkout-browser');
      console.log('PASS browser SDK, real CORS preflight, cross-origin OTLP/HTTP and nested attributes');
    }finally{await other.close();sample.close();}
    await goto('parsers','#samples');
    await fill('#samples','{"level":"INFO","amount":90}');await text('#summary','成功 1 / 1');
    await $('#kind').selectOption('regex');await visible('#custom-pattern');
    await fill('#pattern','^(?P<body>.+)$');await fill('#rule-name','保留原文');
    await $('#binding').selectOption({label:'数据源 · 支付服务'});
    await click('[value=test]');await visible('#enable');await click('#enable');await closed();await text('#rules .badge','v1');
    await click('[data-edit]');await fill('#pattern','^(?P<raw>.+)$');await click('[value=test]');await click('#enable');await closed();await text('#rules .badge','v2');
    await click('[data-history]');await click('[data-version="1"]');await click('[data-confirm]');await closed();await text('#rules .badge','v1');
    await write(token,[{log_id:'parser-failure',service:'payments',message:'invalid\n<svg onload="window.unsafe=true">'}]);
    await goto('parsers','#rules [data-failures]');
    await click('[data-failures]');await text('.sample-fail','invalid');await audit('parser-failure');
    assert.equal(await page.evaluate(()=>window.unsafe),undefined);
    await click('dialog a[href*="parse_error"]');await text('.query-stats','匹配 1 条');
    await goto('sources','#sources [data-failures]');await click('[data-failures]');await text('.sample-fail','invalid');
    await page.keyboard.press('Escape');await closed();
    await goto('parsers','[data-toggle=deactivate]');
    await click('[data-history]');await click('[data-reparse]');
    await $('#reparse-form select').selectOption('1');
    await click('#reparse-form [type=submit]');await text('[data-report]','成功');
    await audit('parser-reparse');
    const parsedDownload=page.waitForEvent('download');
    await click('#reparse-form [data-export]');
    const parsedRows=(await fs.readFile(await (await parsedDownload).path(),'utf8')).trim().split('\n').map(line=>JSON.parse(line));
    assert(parsedRows.some(r=>r.log_id==='parser-failure'&&r.parse_error&&r.parser_version===1));
    assert(parsedRows.some(r=>r.fields?.body));assert.equal(await page.evaluate(()=>window.unsafe),undefined);
    await page.keyboard.press('Escape');await closed();
    assert.equal(await $('[role=switch]').getAttribute('aria-checked'),'true');
    await click('[data-toggle=deactivate]');await click('[data-confirm]');await text('#rules .badge','未启用');
    assert.equal(await $('[role=switch]').getAttribute('aria-checked'),'false');
    console.log('PASS parser detection, sample preview, real backtest, activation and rollback');
    await goto('storage','#policy');
    assert.equal(await $('#trend-type').inputValue(),'compressed_bytes');
    assert(await $('#disk-usage').evaluate(e=>e.max>0&&e.value<=e.max));
    await click('#test-storage');await text('#verified','通过');
    await fill('#price input','0.025');await click('#price button');await text('.metrics','当前存量');
    await click('#add-rule');await fill('#overrides input[list]','payments');await fill('#overrides input[type=number]','14');
    // Change the visible policy during a real in-flight dry run.
    await page.route('**/api/v1/retention?dry_run=true',async route=>{
      const response=await route.fetch();
      await fill('#overrides input[type=number]','15');
      await route.fulfill({response});
    },{times:1});
    await click('#policy [type=submit]');await text('#policy [role=alert]','重新预估');
    assert.equal(await $('dialog[open]').count(),0);
    await fill('#overrides input[type=number]','14');
    interruptedPreview=true;
    await page.route('**/api/v1/retention?dry_run=true',r=>r.abort(),{times:1});
    await click('#policy [type=submit]');await visible('#policy [role=alert] button');
    assert.equal(await $('#overrides input[list]').inputValue(),'payments');
    await click('#policy [role=alert] button');await text('dialog','0 个分区');interruptedPreview=false;
    await text('dialog','payments 保留 14 天');
    const retained=page.waitForResponse(r=>r.url().endsWith('/api/v1/retention')&&r.request().method()==='GET');
    await click('[data-confirm]');await closed();await retained;
    await page.reload();await visible('.override input[list]');assert.equal(await $('#overrides input[type=number]').inputValue(),'14');
    console.log('PASS storage probe, price, retention preview and confirmation');
    await goto('compliance','#del-form');
    await fill('[name=value]','erase-me');await click('#del-form button');await text('#estimate','命中 1 条');
    await click('#register');await click('dialog .modal__foot [data-close]');await closed();
    await click('#register');await click('[data-confirm]');await closed();
    await visible('#requests .record');
    await $('[data-json]').waitFor({state:'visible',timeout:18000});
    const record=page.waitForEvent('download');
    await click('[data-json]');
    assert.equal(JSON.parse(await fs.readFile(await (await record).path(),'utf8')).status,'completed');
    await click('#tab-audit');await visible('#audit-list [data-index]');
    await $('#audit-filter select').selectOption('ai_query');await click('#audit-filter [type=submit]');await text('#audit-list','AI 查询');
    await click('#audit-list [data-index]');await text('dialog pre','SELECT count');await page.keyboard.press('Escape');await closed();
    const exported=page.waitForEvent('download');await click('#export');
    const csv=await fs.readFile(await (await exported).path(),'utf8');
    assert(csv.includes('ai_query')&&!csv.includes('key_revoke')&&!csv.includes(key));
    await $('#audit-filter select').selectOption('console_query');await click('#audit-filter [type=submit]');
    await text('#audit-list','search_logs');
    await $('#audit-list tr').filter({hasText:'search_logs'}).first().locator('[data-index]').click();
    await text('dialog pre','[redacted]');await audit('search-audit');
    assert.equal(await $('dialog pre').getAttribute('tabindex'),'0');
    await $('dialog pre').focus();
    assert(await $('dialog pre').evaluate(el=>el===document.activeElement));
    const entry=JSON.parse(await $('dialog pre').innerText());
    assert.equal(entry.tool,'search_logs');
    assert.equal(entry.caller,'console');
    assert(!entry.sql.includes('timeout')&&!entry.sql.includes(key));
    await page.keyboard.press('Escape');await closed();
    await goto('logs','.log-row');await fill('#log-q','timeout');await click('#query [type=submit]');await visible('#reset');
    console.log('PASS deletion, completion record, audit filters and CSV');
    const pages=[['index','#hourly'],['sources','#sources [data-row]'],['logs','.log-row'],['keys','#write [data-usage]'],['parsers','#rules [data-edit]'],['storage','#policy'],['compliance','#del-form']];
    for(const width of [1280,820,375]){
      await page.setViewportSize({width,height:width<500?812:900});
      for(const [id,selector] of pages){
        await goto(id,selector);await fits(id+' '+width);
        assert.equal(await $('h1').count(),1);
        assert.equal(await $('.side-link[aria-current=page]').count(),1);
        await shot(id+'-'+width);
        if(id==='index'||id==='storage'){
          await text('.metrics','< $0.01');
          const chart=$('.chart-wrap svg');
          await chart.focus();
          const tip=$('.chart-tip');
          const first=await tip.textContent();
          const current=await page.evaluate(()=>{
            const pad=n=>String(n).padStart(2,'0');
            return [Date.now(),Date.now()-60000].map(t=>{
              const d=new Date(t);
              return '截至 '+pad(d.getMonth()+1)+'-'+pad(d.getDate())+' '+pad(d.getHours())+':'+pad(d.getMinutes());
            });
          });
          assert(current.some(v=>first.startsWith(v)),first);
          await chart.press('ArrowLeft');assert.notEqual(await tip.textContent(),first);
          await chart.press('ArrowRight');assert.equal(await tip.textContent(),first);
          await fits(id+' tooltip '+width);
        }
        if(id==='logs'&&width===375){
          // Logs show without scrolling, and the choices are one tap away.
          assert((await $('.log-row').first().boundingBox()).y<700);
          assert(!await $('#levels').isVisible());
          await click('#more');await visible('#levels');await fits('log choices');await shot('log-choices-mobile');await click('#more');
        }
        if(id==='sources'&&width===375){
          await click('[data-add]');await visible('.scenario-grid');await fits('wizard small');await shot('wizard-mobile');
          await page.keyboard.press('Escape');await closed();
        }
        if(id==='compliance'){
          await click('#tab-audit');await visible('#audit-list [data-index]');await fits('audit '+width);await shot('audit-'+width);
        }
      }
      if(width<1024){
        await click('#menu');await visible('.is-side-open');await page.keyboard.press('Escape');
        assert.equal(await $('#menu').getAttribute('aria-expanded'),'false');
      }
      await click('[data-theme-toggle]');
    }
    // A visible menu button must work even if the browser has yet to deliver
    // the media query change event for the new viewport.
    for(let pass=0;pass<5;pass++){
      await page.setViewportSize({width:1280,height:850});
      await page.setViewportSize({width:375,height:812});
      await $('#menu').press('Enter');
      await visible('.is-side-open');
      assert(await page.evaluate(()=>document.activeElement.id==='hide-menu'&&document.querySelector('.app__main').inert));
      await page.keyboard.press('Escape');
      assert(await page.evaluate(()=>document.activeElement.id==='menu'&&document.querySelector('#side').inert));
    }
    console.log('PASS seven pages at 375, 820 and 1280 pixels, light/dark, mobile keyboard and live resize');
    await page.setViewportSize({width:1280,height:850});
    await goto('sources','[data-add]');await click('[data-add]');await visible('.scenario-grid');
    await click('[data-id=file]');await click('#next');
    await fill('#step [name=name]','文件接入');await fill('#step [name=service]','imports');
    await click('#step button[type=submit]');await visible('#copy-token');
    await click('.check-row input');await click('#verify');await visible('#upload');
    const firstValid='{"log_id":"import-a","ts":"2023-04-01T03:00:00Z","message":"first entry"}\n';
    const importRows=async rest=>{
      await $('#upload [name=file]').setInputFiles({name:'events.ndjson',mimeType:'application/x-ndjson',buffer:Buffer.from(firstValid+rest)});
      await click('#upload [type=submit]');
    };
    await importRows('bad line\n');await text('#upload [role=alert]','record 2');
    await text('#poll','请先处理');await visible('#upload [role=alert]');
    await importRows('{"log_id":"import-b","message":"second entry"}\n');
    await text('.waiting','已收到第一条日志');await click('#step a[href*="logs.html"]');
    await text('.log-row','first entry');
    assert.equal(await $('#range').inputValue(),'custom');
    await goto('sources','[data-zone]');
    await text('#sources','文件接入');
    const counts=await page.evaluate(async()=> (await (await fetch('/api/v1/sources')).json()).items.map(s=>[s.service,s.per24h]));
    assert.equal(new Map(counts).get('imports'),2);
    console.log('PASS wizard partial failure, historical event navigation, corrected file and no duplicate');
    await goto('keys','#write [data-usage]');
    const bound=$('#write [data-row]').filter({hasText:'支付服务 write'});
    await bound.locator('[data-revoke]').click();await click('[data-confirm]');await closed();
    await bound.getByText('已吊销').waitFor();
    await goto('sources','[data-reconnect]');await click('[data-reconnect]');await click('dialog [type=submit]');
    const restored=await takeKey();assert.match(restored,/^cairn_w_/);assert.notEqual(restored,token);
    await write(restored,[{log_id:'restored',message:'new source key'}]);
    console.log('PASS reconnect a source with a replacement write token');
    await click('#help');await visible('dialog[open] a[href$="10-collectors.html"]');await audit('help');
    const guideHref=await $('dialog[open] a[href$="10-collectors.html"]').getAttribute('href');
    await page.goto(guideHref);await visible('main.prose h1');await fontsReady();
    for (const width of [1280,375]){
      await page.setViewportSize({width,height:812});
      for (const guide of ['10-collectors','12-api']){
        await click('.toc a[href="'+guide+'.html"]');
        await visible('main.prose h1');await fontsReady();
        await fits(guide+' '+width);
        assert.equal(await $('.toc [aria-current=page]').getAttribute('href'),guide+'.html');
        if(guide==='12-api')await visible('#用本机模型排查一条-trace');
        assert.equal(await $('main.prose h1').count(),1);
        await audit(guide+'-'+width);
        if(guide==='10-collectors'&&images&&browserName!=='webkit'){
          await page.screenshot({path:path.join(images,'guide-'+width+'.png'),caret:'initial'});
        }
      }
      for(const id of sources){
        const guide='connect-'+id+'.html';
        await click('.toc a[href="10-collectors.html"]');await fontsReady();
        await click('main.prose a[href="'+guide+'"]');await fontsReady();
        await visible('main.prose #验证');await visible('main.prose #排查');
        assert.equal(await $('.toc [aria-current=page]').getAttribute('href'),guide);
        await fits(guide+' '+width);await audit(guide+'-'+width);
      }
      await click('[data-theme-toggle]');
    }
    console.log('PASS 12 wizard guides at desktop and mobile widths');
    await click('.nav__actions a');await visible('#hourly');await fontsReady();
    console.log('PASS offline help, guide navigation, local assets and return to console');
    await page.setViewportSize({width:1280,height:850});
    await click('#logout');await visible('#login');await login('viewer',viewer);await visible('#hourly');
    assert.equal(await $('.side-link').count(),2);
    await fontsReady();await page.goto('/console/keys.html');await visible('#hourly');await fontsReady();
    await goto('logs','.log-row');
    assert.equal((await context.request.get('/api/v1/keys')).status(),403);
    // The session ends while something is typed: it is still there after signing in elsewhere.
    await fill('#log-q','kept words');await context.clearCookies();await click('#query button[type=submit]');
    await visible('dialog[open] [data-resume]');await click('[data-resume]');await text('dialog[open] [role=alert]','还没有登录');
    const again=await context.newPage();
    await again.goto(origin+'/console/');await again.locator('[name=username]').fill('viewer');await again.locator('[name=password]').fill(viewer);
    await again.locator('#login button').click();await again.locator('.side-nav').waitFor();await again.close();
    // Focus may already have been noticed and closed the dialog.
    if(await $('dialog[open] [data-resume]').count())await $('[data-resume]').click({timeout:2000}).catch(()=>{});
    await closed();assert.equal(await $('#log-q').inputValue(),'kept words');
    await click('#query button[type=submit]');await visible('.empty, .log-row');
    await click('#logout');await visible('#login');
    if(auditScript)console.log('Accessibility scans',audits);
    assert.deepEqual(issues,[]);
    console.log('PASS restricted viewer, protected routes, logout');
  }catch(e){
    if(page&&!page.isClosed()){
      console.error('Page',page.url(),'errors',issues.slice(0,3),await page.locator('[role=alert]:visible').allTextContents());
    }
    throw e;
  }finally{
    await browser?.close();
    if(server.exitCode===null&&server.signalCode===null){const exited=once(server,'exit');server.kill('SIGTERM');await exited;}
    await fs.rm(dir,{recursive:true,force:true});
  }
}
suite().catch(e=>{console.error(e);process.exitCode=1;});
