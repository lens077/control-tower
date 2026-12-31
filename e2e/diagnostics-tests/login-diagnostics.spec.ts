import { test, expect } from "@playwright/test";
import { createServer } from "node:http";
import { classifyLoginText, diagnoseLoginFailure, LoginNetworkProbe, matchesConsoleOrigin, safeLocation, waitForAuthenticatedConsole } from "../login-diagnostics";

test("OAuth location and error categories retain no account/credential material", () => {
  expect(safeLocation("https://fake.local/callback?code=synthetic-code&state=synthetic-state#synthetic-token")).toBe("https://fake.local/callback");
  expect(safeLocation("https://example:synthetic-password@fake.local/unknown/synthetic-id")).toBe("https://fake.local/(path omitted)");
  expect(matchesConsoleOrigin(new URL("https://console.example/callback?code=synthetic"), "https://console.example")).toBe(true);
  expect(matchesConsoleOrigin(new URL("https://console.example.attacker.test/"), "https://console.example")).toBe(false);
  expect(matchesConsoleOrigin(new URL("https://console.example/panel/callback"), "https://console.example/panel")).toBe(true);
  expect(matchesConsoleOrigin(new URL("https://console.example/panel-other"), "https://console.example/panel")).toBe(false);
  expect(classifyLoginText("Redirect URI doesn't exist in the allowed Redirect URI")).toContain("redirect_not_allowed");
  expect(classifyLoginText("Password Code WebAuthn Face ID Username Password Sign In")).toEqual([]);
  expect(diagnoseLoginFailure(true, [], {postCount:0,authPathCount:0,failed:0,pending:0,http:{}})).toContain("未观测到同源 POST");
  expect(diagnoseLoginFailure(false, [], undefined)).toContain("未确认控制台登录");
});

test("synthetic login POST responds HTTP 200 but transient credential error is retained only as classification", async ({ page }) => {
  const server = createServer((req, res) => {
    if (req.method === "POST" && req.url === "/api/login") {
      // The body can contain a username/password; the test fixture does not persist it.
      req.resume(); res.writeHead(200, {"content-type":"application/json"});
      res.end(JSON.stringify({status:"error", message:"incorrect synthetic account"})); return;
    }
    res.writeHead(200, {"content-type":"text/html"});
    res.end(`<!doctype html><button id="submit">Sign In</button><script>
      document.querySelector('#submit').onclick=async()=>{
        await fetch('/api/login',{method:'POST',body:'username=synthetic&password=never-log-this'});
        const alert=document.createElement('div');alert.setAttribute('role','alert');
        alert.textContent='Incorrect credentials for synthetic-account@example.invalid';
        document.body.append(alert);setTimeout(()=>alert.remove(),100);
      }
    </script>`);
  });
  await new Promise<void>(resolve => server.listen(0,"127.0.0.1",resolve));
  const address=server.address();
  if (!address || typeof address==="string") throw Error("fixture listen failed");
  const origin=`http://127.0.0.1:${address.port}`;
  try {
    await page.route("**/*", route => route.request().url().startsWith(origin+"/") ? route.continue() : route.abort("blockedbyclient"));
    await page.goto(origin+"/login/oauth/authorize");
    const probe=new LoginNetworkProbe(page,origin);
    await probe.installAlertObserver();
    const response=page.waitForResponse(res => res.url().endsWith("/api/login"));
    await page.getByRole("button",{name:"Sign In"}).click();
    expect((await response).status()).toBe(200);
    await expect(page.getByRole("alert")).toHaveCount(0);
    const network=probe.summary(),signals=await probe.alertSignals();
    probe.dispose();
    expect(network).toEqual({postCount:1,authPathCount:1,failed:0,pending:0,http:{200:1}});
    expect(signals).toContain("credentials_rejected");
    expect(diagnoseLoginFailure(true,signals,network)).toContain("凭据拒绝");
    expect(JSON.stringify({network,signals})).not.toContain("synthetic-account");
    expect(JSON.stringify({network,signals})).not.toContain("never-log-this");
    expect(diagnoseLoginFailure(true,[],network)).toContain("不能判断登录成功");
  } finally {
    await new Promise<void>(resolve => server.close(()=>resolve()));
  }
});

test("synthetic failing or blocked same-origin submit is distinguished from no submit without reading body", async ({ page }) => {
  const server=createServer((req,res)=>{
    if (req.method==="POST") { req.resume();res.writeHead(401);res.end("private error body");return; }
    res.end("<button id=b>submit</button><script>b.onclick=()=>fetch('/api/login',{method:'POST'}).catch(()=>{})</script>");
  });
  await new Promise<void>(resolve=>server.listen(0,"127.0.0.1",resolve));
  const address=server.address();
  if(!address||typeof address==="string")throw Error("fixture listen failed");
  const origin=`http://127.0.0.1:${address.port}`;
  try{
    await page.route("**/*",r=>r.request().url().startsWith(origin+"/")?r.continue():r.abort());
    await page.goto(origin+"/");
    const probe=new LoginNetworkProbe(page,origin);
    expect(probe.summary().postCount).toBe(0);
    const seen=page.waitForResponse(r=>r.url().endsWith("/api/login"));
    await page.getByRole("button",{name:"submit"}).click();expect((await seen).status()).toBe(401);
    expect(diagnoseLoginFailure(true,[],probe.summary())).toContain("HTTP 错误");
    await page.route("**/api/login",r=>r.abort());
    const failed=page.waitForEvent("requestfailed");
    await page.getByRole("button",{name:"submit"}).click();await failed;
    expect(probe.summary().failed).toBe(1);
    expect(diagnoseLoginFailure(true,[],probe.summary())).toContain("阻断");
    probe.dispose();
  } finally {
    await new Promise<void>(resolve=>server.close(()=>resolve()));
  }
});


test("same-origin callback is insufficient: authenticated logout control is still required", async ({ page }) => {
  const server=createServer((req,res)=>{
    res.writeHead(200,{"content-type":"text/html; charset=utf-8"});
    res.end(req.url==="/ready" ? "<button>登出</button>" : "<h1>OAuth callback: still signed out</h1>");
  });
  await new Promise<void>(resolve=>server.listen(0,"127.0.0.1",resolve));
  const address=server.address();
  if(!address||typeof address==="string")throw Error("fixture listen failed");
  const origin=`http://127.0.0.1:${address.port}`;
  try{
    await page.route("**/*",r=>r.request().url().startsWith(origin+"/")?r.continue():r.abort());
    await page.goto(origin+"/callback?code=synthetic");
    await expect(waitForAuthenticatedConsole(page,origin,300)).rejects.toThrow(/Timeout/);
    await page.goto(origin+"/ready");
    await waitForAuthenticatedConsole(page,origin,1000);
  } finally {
    await new Promise<void>(resolve=>server.close(()=>resolve()));
  }
});
