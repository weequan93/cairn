import { $, $$, api, esc, info, alertBox, task, toast } from './ui.js';

// What the operator has to say, and terms this person has yet to agree to.
// Hiding an announcement lasts; the terms stay until they are agreed to.
export function showAnnouncements(){
  const key=n=>'cairn.announcement.'+n.id;
  const link=(url,text)=>`<a href="${esc(url)}" target="_blank" rel="noopener noreferrer">${text}</a>`;
  api('announcements').then(({items,terms})=>{
    const box=$('#announcements');
    if(!box)return;
    const shown=items.filter(n=>!localStorage.getItem(key(n)));
    box.innerHTML=(terms?info(`<strong>服务条款和隐私政策已更新</strong><p>请阅读${link(terms.terms_url,'服务条款')}和${link(terms.privacy_url,'隐私政策')}（版本 ${esc(terms.version)}）。</p>
        <button type="button" class="btn btn--secondary btn--sm" id="agree">我已阅读并同意</button>${alertBox}`,true):'')+
      shown.map((n,i)=>info(`<strong>${esc(n.title)}</strong><p class="announcement-text">${esc(n.text)}</p>
        ${n.url?link(n.url,'了解详情'):''} <button type="button" class="btn btn--link btn--sm" data-read="${i}">知道了</button>`)).join('');
    if(terms)$('#agree').onclick=e=>task(e.currentTarget,$('[role=alert]',box),async()=>{
      await api('terms','POST',{version:terms.version});
      $('#agree').closest('.callout').remove();toast('已记录你的同意');
    });
    $$('[data-read]',box).forEach(b=>b.onclick=()=>{localStorage.setItem(key(shown[b.dataset.read]),'1');b.closest('.callout').remove();});
  }).catch(()=>{}); // the page works without them
}
