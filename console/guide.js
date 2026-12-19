import {copyText,ico} from './ui.js';

// Only add keyboard stops when the reader actually needs to scroll.
function setScrollable(node) {
  if(node.scrollWidth>node.clientWidth+1 || node.scrollHeight>node.clientHeight+1){
    node.tabIndex=0;
  }else{
    node.removeAttribute('tabindex');
  }
}
const observer=new ResizeObserver(entries=>entries.forEach(({target})=>setScrollable(target)));
let heading;
for(const el of document.querySelectorAll('main h2,main h3,main .code,main .table-wrap')){
  if(el.matches('h2,h3')){
    heading=el;
    continue;
  }
  const code=el.querySelector('pre');
  const target=code||el;
  target.setAttribute('role','group');
  target.setAttribute('aria-label',(heading?.textContent||'使用指南')+(code?'代码示例':'参考表格'));
  if(code){
    const button=document.createElement('button');
    button.type='button';
    button.className='btn btn--sm copy-code';
    button.innerHTML=ico('copy')+'复制';
    button.onclick=()=>copyText(code.textContent,button);
    el.querySelector('.code__bar')?.append(button);
  }
  setScrollable(target);
  observer.observe(target);
}
document.fonts.ready.then(()=>document.querySelectorAll('main pre,main .table-wrap').forEach(setScrollable));
