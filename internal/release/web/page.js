// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later
"use strict";

const main = document.querySelector("main");
const statusLine = document.getElementById("status");
const buttons = [...document.querySelectorAll("button")];

const toBase64 = (buf) => btoa(Array.from(new Uint8Array(buf), (b) => String.fromCharCode(b)).join(""));
const fromBase64 = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));

function say(text, kind) {
  statusLine.textContent = text;
  statusLine.className = kind || "";
}

function enable(on) {
  for (const b of buttons) b.disabled = !on;
}

async function post(path, body) {
  const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  const answer = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(answer.error || "the server answered " + r.status);
  return answer;
}

// What a browser says when the key or the person stops: its own words help little.
function explain(e) {
  if (e.name === "NotAllowedError") return "The key was not used: cancelled, timed out, or not one that is pinned.";
  if (e.name === "NotSupportedError") return "This browser cannot use an ML-DSA-87 passkey. Use Chrome.";
  return e.message;
}

function approvalPage() {
  const base = "/r/" + main.dataset.page;
  const expires = Number(main.dataset.expires) * 1000;
  const left = document.getElementById("left");
  let ended = false;

  const end = (text, kind) => {
    ended = true;
    enable(false);
    say(text, kind);
  };
  const tick = () => {
    const s = Math.max(0, Math.round((expires - Date.now()) / 1000));
    left.textContent = s > 0 ? Math.floor(s / 60) + ":" + String(s % 60).padStart(2, "0") + " left" : "expired";
    if (s === 0 && !ended) end("This request has expired. Nothing was changed.", "bad");
  };
  tick();
  setInterval(tick, 1000);

  const show = (state) => {
    if (state === "approved") end("Approved. The hosts check it themselves and install it, the canary first.", "good");
    if (state === "rejected") end("Rejected. Nothing was changed.", "bad");
  };
  show(main.dataset.state);
  setInterval(async () => {
    if (ended) return;
    const r = await fetch(base + "/state").catch(() => null);
    if (r && r.ok) show((await r.json()).state);
  }, 5000);

  document.getElementById("approve").addEventListener("click", async () => {
    enable(false);
    say("Use your security key…");
    try {
      // what is signed is made from the statement this page shows, not from something else the server sent
      const statement = new TextEncoder().encode(document.getElementById("statement").textContent);
      const cred = await navigator.credentials.get({
        publicKey: {
          challenge: await crypto.subtle.digest("SHA-512", statement),
          rpId: main.dataset.site,
          allowCredentials: main.dataset.credentials.split(",").map((id) => ({ type: "public-key", id: fromBase64(id) })),
          userVerification: "required",
          timeout: 120000,
        },
      });
      say("Sending the approval…");
      await post(base + "/approve", {
        authenticator_data: toBase64(cred.response.authenticatorData),
        client_data: toBase64(cred.response.clientDataJSON),
        signature: toBase64(cred.response.signature),
      });
      show("approved");
    } catch (e) {
      if (ended) return;
      say(explain(e), "bad");
      enable(true);
    }
  });
  document.getElementById("reject").addEventListener("click", async () => {
    enable(false);
    try {
      await post(base + "/reject", {});
      show("rejected");
    } catch (e) {
      say(explain(e), "bad");
      enable(!ended);
    }
  });
}

function passkeyPage() {
  document.getElementById("make").addEventListener("click", async () => {
    enable(false);
    say("Use your security key…");
    try {
      const cred = await navigator.credentials.create({
        publicKey: {
          challenge: crypto.getRandomValues(new Uint8Array(32)),
          rp: { id: main.dataset.site, name: "Hermes" },
          user: { id: crypto.getRandomValues(new Uint8Array(32)), name: "hermes-deploys", displayName: "Hermes deploys" },
          pubKeyCredParams: [{ type: "public-key", alg: -50 }], // ML-DSA-87, and nothing weaker
          authenticatorSelection: { residentKey: "required", requireResidentKey: true, userVerification: "required" },
          hints: ["security-key"],
          attestation: "none",
          timeout: 120000,
        },
      });
      const answer = await post("/passkey/line", {
        authenticator_data: toBase64(cred.response.getAuthenticatorData()),
        comment: document.getElementById("comment").value,
      });
      document.getElementById("line").value = answer.line;
      document.getElementById("fingerprint").textContent = answer.fingerprint;
      document.getElementById("made").hidden = false;
      say("The passkey is made. It approves nothing until its line is pinned on the hosts.", "good");
    } catch (e) {
      say(explain(e), "bad");
    }
    enable(true);
  });
  document.getElementById("copy").addEventListener("click", async () => {
    await navigator.clipboard.writeText(document.getElementById("line").value);
    say("Copied.", "good");
  });
}

if (!window.PublicKeyCredential) {
  enable(false);
  say("This browser has no passkeys here.", "bad");
} else if (main.dataset.page) {
  approvalPage();
} else {
  passkeyPage();
}
