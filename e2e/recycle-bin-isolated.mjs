/* Run only via TestRecycleBrowserIsolated with a loopback origin. No production endpoints. */
import { chromium } from "@playwright/test";
import assert from "node:assert/strict";
import path from "node:path";
import fs from "node:fs";
const base = process.argv[2];assert.match(base,/^http:\/\/127\.0\.0\.1:\d+$/);
const output = process.env.CONFIG_RECYCLE_BROWSER_EVIDENCE;
assert(output,"evidence folder is required");fs.mkdirSync(output,{recursive:true});
const browser=await chromium.launch({headless:true});
const errors=[],shots=[],tests=[];let routeFenceProof=null;
async function check(name,fn){await fn();tests.push({name,status:"PASS"});}
async function shot(p,name){const file=path.join(output,name+".png");await p.screenshot({path:file,animations:"disabled"});shots.push(path.basename(file));}
async function pageFor(colorScheme,viewport){
 const ctx=await browser.newContext({locale:"zh-CN",colorScheme,viewport});
 const p=await ctx.newPage();p.on("pageerror",e=>errors.push(e.message));await p.route("**/*",r=>r.request().url().startsWith(base+"/")?r.continue():r.abort());
 await p.goto(base+"/edit?ns=product&env=prod&key=bootstrap.yaml");await p.getByRole("button",{name:"删除",exact:true}).waitFor({state:"visible",timeout:30000});
 await p.waitForFunction(()=>[...document.querySelectorAll("button")].some(b=>b.textContent.trim()==="删除"&&!b.disabled),null,{timeout:20000});
 return {ctx,p};
}
const click=(p,name)=>p.getByRole("button",{name,exact:true}).click();
try{
 const {ctx,p}=await pageFor("light",{width:1440,height:900});
 await check("删除确认：取消不写",async()=>{await shot(p,"01-before-light");await click(p,"删除");await p.getByRole("dialog").waitFor();assert.match(await p.getByRole("dialog").innerText(),/7 天/);await shot(p,"02-confirm-light");await click(p,"取消");await p.getByRole("dialog").waitFor({state:"hidden"});assert(await p.getByRole("button",{name:"删除",exact:true}).isEnabled());});
 await check("路由回滚反例：新端能力查询成功后切到旧服务，拒绝且配置及历史完全未变",async()=>{
  const before=await (await p.request.get(base+"/__test/recycle-rollback-proof")).json();
  assert.equal(before.unchanged,true);assert(before.newListCalls>0);assert.equal(before.oldDeleteCalls,0);
  await click(p,"删除");await p.getByRole("dialog").waitFor();
  // The button is enabled after the successful v2 ListDeletedKeys query;
  // this request is deliberately routed to the separate legacy mux.
  await p.setExtraHTTPHeaders({"X-Test-Backend":"legacy"});
  const responseWait=p.waitForResponse(r=>r.url().endsWith("/config.v1.ConfigService/RecycleKey"));
  await click(p,"移至回收站");
  const response=await responseWait;assert.equal(response.status(),404);
  assert(await p.getByRole("dialog").isVisible());
  await p.getByRole("dialog").getByRole("alert").waitFor();
  assert.match(await p.getByRole("dialog").getByRole("alert").innerText(),/未执行删除/);
  await shot(p,"13-legacy-route-rejected");
  await p.setExtraHTTPHeaders({});
  const proof=await (await p.request.get(base+"/__test/recycle-rollback-proof")).json();
  assert.equal(proof.unchanged,true);assert.equal(proof.oldDeleteCalls,0);assert.equal(proof.oldRecycleMisses,1);
  routeFenceProof={...proof,httpStatus:response.status()};
  assert.equal(await p.getByRole("button",{name:"撤销",exact:true}).count(),0);
  await click(p,"取消");
 });
 await check("软删及撤销真实 API",async()=>{await click(p,"删除");await click(p,"移至回收站");await p.getByRole("button",{name:"撤销",exact:true}).waitFor();await shot(p,"03-undo-light");await click(p,"撤销");await p.getByText("已恢复配置：bootstrap.yaml",{exact:false}).waitFor();});
 await check("回收、恢复、冲突及永久删除",async()=>{await p.goto(base+"/edit?ns=product&env=prod&key=bootstrap.yaml");await p.getByRole("button",{name:"删除",exact:true}).waitFor({timeout:30000});await click(p,"删除");await click(p,"移至回收站");await p.getByRole("button",{name:"撤销",exact:true}).waitFor();await click(p,"关闭");await p.getByRole("link",{name:/回收站/}).click();await p.getByRole("heading",{name:/回收站/}).waitFor();await p.getByText("bootstrap.yaml",{exact:true}).waitFor();assert.equal(await p.getByText("expired.yaml",{exact:true}).count(),0);
  assert.match(await p.locator("[data-recycle-id]").filter({hasText:"secrets/old.yaml"}).innerText(),/\*\*\*\*\*\*/);
  await p.getByRole("textbox",{name:"搜索命名空间、环境或 key"}).fill("bootstrap.yaml");
  assert.equal(await p.locator("[data-recycle-id]").count(),1);
  await p.getByRole("textbox",{name:"搜索命名空间、环境或 key"}).fill("");
  await shot(p,"04-trash-light");
  const row=p.locator("[data-recycle-id]").filter({hasText:"bootstrap.yaml"});await row.getByRole("button",{name:"恢复",exact:true}).click();await p.getByRole("dialog").waitFor();await shot(p,"05-restore-light");await click(p,"确认恢复");await row.waitFor({state:"hidden"});
  const conflict=p.locator("[data-recycle-id]").filter({hasText:"routes.yaml"});await conflict.getByRole("button",{name:"恢复",exact:true}).click();assert.match(await p.getByRole("dialog").innerText(),/不能覆盖/);await shot(p,"06-conflict-light");assert.equal(await p.getByRole("button",{name:"确认恢复"}).count(),0);await click(p,"取消");
  const retired=p.locator("[data-recycle-id]").filter({hasText:"legacy/cache.yaml"});await retired.getByRole("button",{name:"永久删除",exact:true}).click();await shot(p,"07-purge-light");await p.getByRole("dialog").getByRole("button",{name:"永久删除",exact:true}).click();await retired.waitFor({state:"hidden"});
 });await ctx.close();
 const dark=await pageFor("dark",{width:1440,height:900});await check("深色回收站/确认",async()=>{await shot(dark.p,"08-before-dark");await click(dark.p,"删除");await shot(dark.p,"09-confirm-dark");await click(dark.p,"取消");await dark.p.getByRole("link",{name:/回收站/}).click();await dark.p.getByRole("heading",{name:/回收站/}).waitFor();await shot(dark.p,"10-trash-dark");});await dark.ctx.close();
 const mobile=await pageFor("light",{width:390,height:844});await check("窄屏确认/回收站",async()=>{await click(mobile.p,"删除");await mobile.p.getByRole("dialog").waitFor();await shot(mobile.p,"11-mobile-confirm");assert(await mobile.p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));await click(mobile.p,"取消");await mobile.p.getByRole("link",{name:/回收站/}).click();await mobile.p.getByRole("heading",{name:/回收站/}).waitFor();await shot(mobile.p,"12-mobile-trash");assert(await mobile.p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));});await mobile.ctx.close();
 assert.deepEqual(errors,[]);
 fs.writeFileSync(path.join(output,"verification.json"),JSON.stringify({status:"PASS",tests,shots,errors,routeFenceProof,scope:"Actual application bundle, real Connect+isolated PostgreSQL, synthetic test OIDC"},null,2));console.log(JSON.stringify({tests:tests.length,shots:shots.length,errors}));
}catch(e){fs.writeFileSync(path.join(output,"verification.json"),JSON.stringify({status:"FAIL",tests,shots,errors,message:String(e)},null,2));throw e;}finally{await browser.close()}
