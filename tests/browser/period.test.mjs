import assert from 'node:assert/strict';
import test from 'node:test';
import {readFile} from 'node:fs/promises';

const source=(await readFile(new URL('../../console/views.js',import.meta.url),'utf8')).replace(/^import .*$/m,'');
const {period}=await import('data:text/javascript,'+encodeURIComponent(source));
const now=new Date(2026,11,26,10,30).getTime();
const hours=text=>{const p=period(text,now);return p.range==='custom'?(Date.parse(p.to)-Date.parse(p.from))/3600000:p.range;};

test('a question names its period in many ways',()=>{
  for(const [text,want] of [
    ['过去 3 天 payments 的错误',72],['最近 30 天的错误',720],['最近 8 小时报错',8],['最近 30 分钟',.5],['最近半小时',.5],
    ['最近三天',72],['两周内',336],['最近十五天',360],['二十四小时',"24h"],['一周内的错误','7d'],['7 天','7d'],['17 天',408],
    ['15 分钟','15m'],['1 小时','1h'],['一个月',720],['last 2 days',48],['last 30 minutes',.5],['errors in the last week','7d'],['6h',6],
    ['昨天的错误',24],['前天',24],['今天的错误',10.5],['payments 的错误','1h'],['12 月 5 日的订单','1h']
  ])assert.equal(hours(text),want,text);
  assert.equal(new Date(period('昨天',now).to).getTime(),new Date(2026,11,26).getTime());
});
