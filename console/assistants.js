import { $, $$, esc, codeBlock, bindCopy, ico } from './ui.js';

// How each assistant is told about this instance. The key stays out of the
// files: it comes from the environment, or the program asks for it.
const json=value=>JSON.stringify(value,null,2);
const clients=[
  ['claude','Claude Code','终端 · sh / zsh','在保存了密钥的同一个终端运行。命令会把密钥写入本机的 Claude Code 配置。',
    url=>`claude mcp add --transport http cairn ${url} \\\n  --header "Authorization: Bearer $CAIRN_READ_TOKEN"`],
  ['cursor','Cursor','~/.cursor/mcp.json','已有其他服务时，只添加 cairn 这一段。启动 Cursor 的环境需要有 CAIRN_READ_TOKEN。',
    url=>json({mcpServers:{cairn:{url,headers:{Authorization:'Bearer ${env:CAIRN_READ_TOKEN}'}}}})],
  ['vscode','VS Code','.vscode/mcp.json','首次启动时会询问密钥，并由 VS Code 安全保存。',
    url=>json({inputs:[{type:'promptString',id:'cairn-key',description:'Cairn AI 只读密钥',password:true}],
      servers:{cairn:{type:'http',url,headers:{Authorization:'Bearer ${input:cairn-key}'}}}})],
  ['codex','Codex','~/.codex/config.toml','启动 Codex 的环境需要有 CAIRN_READ_TOKEN。',
    url=>`[mcp_servers.cairn]\nurl = "${url}"\nbearer_token_env_var = "CAIRN_READ_TOKEN"`]
];

export function assistantSetup(url){
  return `<div class="flow">
    <p class="muted">先创建一个 AI 只读密钥，保存到环境变量 <code>CAIRN_READ_TOKEN</code>，再按你使用的助手配置。AI 只能读取密钥范围内的日志，敏感内容会先脱敏。</p>
    <div class="chips" role="group" aria-label="选择 AI 助手">${clients.map(([id,name],i)=>`<button type="button" class="chip" value="${id}" aria-pressed="${!i}">${name}</button>`).join('')}</div>
    ${clients.map(([id,,file,note,text],i)=>`<div class="flow compact" data-client="${id}" ${i?'hidden':''}>${codeBlock(file,text(url))}<small class="muted">${esc(note)}</small></div>`).join('')}
    <p class="muted">其他支持 Streamable HTTP 的 MCP 客户端：地址填 <code>${esc(url)}</code>，请求头填 <code>Authorization: Bearer 密钥</code>。只支持 OAuth 登录的助手暂时不能连接。
      <a class="setup-link" href="/console/guide/12-api.html#mcp-排障" target="_blank" rel="noopener noreferrer">查看可用工具 ${ico('external')}</a></p>
  </div>`;
}

export function bindAssistants(root){
  bindCopy(root);
  const choices=$$('[data-client]',root);
  const buttons=$$('.chip',$('[aria-label="选择 AI 助手"]',root));
  buttons.forEach(b=>b.onclick=()=>{
    buttons.forEach(x=>x.setAttribute('aria-pressed',String(x===b)));
    choices.forEach(c=>{c.hidden=c.dataset.client!==b.value;});
  });
}
