import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { omniMailRequiresEmail, proxyTemplateState, registrationForm, serviceBindingSchema, settingsSchema } from "./settings-model.ts";

describe("proxy template detection", () => {
  it("recognizes a single username marker in standard and four-part addresses", () => {
    for (const raw of [
      "http://user-{account}:pw@proxy.example:8080", "socks5h://{account}:a%3Ab@proxy.example:1080",
      " 127.0.0.1:3128:name-{account}:a:b ",
    ]) {
      const state = proxyTemplateState(raw);
      assert.equal(state.checked, true);
      assert.equal(state.issue, undefined);
      assert.equal(proxyTemplateState(raw, undefined, false).issue, "removeTemplate");
    }
  });
  it("does not infer a template from fixed session IDs, protocols or passwords", () => {
    for (const raw of ["http://user-sid-123:session@proxy:80", "socks5://u%7Baccount%7D:p@proxy:1080", "ss://opaque@proxy:80"]) {
      assert.equal(proxyTemplateState(raw).checked, false);
      assert.equal(proxyTemplateState(raw).issue, undefined);
    }
    for (const raw of [
      "http://user:{account}@proxy:80", "http://user@{account}:80", "socks5://{account}{account}@proxy:1080",
      "trojan://{account}@proxy:443", "127.0.0.1:80:user:{account}", "127.0.0.1:0:{account}:pw",
    ]) {
      assert.equal(proxyTemplateState(raw).issue, "invalidTemplate");
    }
  });
  it("uses saved metadata until an address is entered and requires deliberate edits", () => {
    assert.equal(proxyTemplateState("", true).checked, true);
    assert.equal(proxyTemplateState("   ", true, false).issue, "removeTemplate");
    assert.equal(proxyTemplateState("http://proxy:8080", true).checked, false);
    assert.equal(proxyTemplateState("http://proxy:8080", false, true).issue, "missingTemplate");
    assert.equal(proxyTemplateState("", false, true).issue, "missingTemplate");
  });
});

const chatgpt = settingsSchema.shape.providerChatGPT;
const defaults = { imageConversationModel: "", outputTokenLimit: 16384, visionTokens: 256, defaultImageModel: "", cloudflareClearance: false };

describe("ChatGPT provider settings", () => {
  it("accepts the backend defaults and trims model names", () => {
    assert.deepEqual(chatgpt.parse(defaults), defaults);
    assert.equal(chatgpt.parse({ ...defaults, imageConversationModel: " gpt-5 " }).imageConversationModel, "gpt-5");
  });

  it("enforces the backend ranges", () => {
    for (const outputTokenLimit of [0, 131_073, 1.5]) assert.equal(chatgpt.safeParse({ ...defaults, outputTokenLimit }).success, false);
    for (const visionTokens of [-1, 100_001]) assert.equal(chatgpt.safeParse({ ...defaults, visionTokens }).success, false);
    assert.equal(chatgpt.safeParse({ ...defaults, outputTokenLimit: 131_072, visionTokens: 0 }).success, true);
  });
});

const adobe = settingsSchema.shape.providerAdobe;
const minute = { value: 1, unit: "m" } as const;

const web = settingsSchema.shape.providerWeb;
const webDefaults = {
  baseURL: "https://grok.com", clearanceMode: "manual", flareSolverrURL: "",
  clearanceTimeout: minute, clearanceRefresh: { value: 10, unit: "m" },
  quotaTimeout: { value: 25, unit: "s" }, chatTimeout: { value: 2, unit: "m" },
  streamIdleTimeout: { value: 90, unit: "s" }, imageTimeout: { value: 3, unit: "m" }, videoTimeout: { value: 10, unit: "m" },
  mediaConcurrency: 4, allowNSFW: false, freeVideoDurationCap: 6,
  recoveryBackoffBase: minute, recoveryBackoffMax: { value: 1, unit: "h" },
} as const;

describe("Grok Web provider settings", () => {
  it("accepts native settings without a signing or browser service", () => {
    assert.deepEqual(web.parse(webDefaults), webDefaults);
    assert.equal(Object.keys(web.shape).some((key) => /statsig|castle|browser/i.test(key)), false);
  });

  it("retains timeout and clearance validation", () => {
    assert.equal(web.safeParse({ ...webDefaults, streamIdleTimeout: { value: 3, unit: "m" } }).success, false);
    assert.equal(web.safeParse({ ...webDefaults, clearanceMode: "on_demand" }).success, false);
    assert.equal(web.safeParse({ ...webDefaults, clearanceMode: "on_demand", flareSolverrURL: "http://flaresolverr:8191" }).success, true);
    assert.equal(web.safeParse({ ...webDefaults, recoveryBackoffMax: { value: 30, unit: "s" } }).success, false);
  });
});

describe("Adobe provider settings", () => {
  it("accepts an empty, internal or public HTTPS mint URL", () => {
    for (const sherlockMintAPI of ["", "http://mint:8777", "http://127.0.0.1:8777", "https://mint.example.com"]) {
      assert.equal(adobe.safeParse({ sherlockMintAPI, timeout: minute }).success, true, sherlockMintAPI);
    }
  });

  it("matches the backend URL policy and timeout range", () => {
    for (const sherlockMintAPI of ["http://mint.example.com:8777", "http://mint:8777/?a=1", "mint:8777"]) {
      assert.equal(adobe.safeParse({ sherlockMintAPI, timeout: minute }).success, false, sherlockMintAPI);
    }
    for (const timeout of [{ value: 4, unit: "s" }, { value: 31, unit: "m" }] as const) {
      assert.equal(adobe.safeParse({ sherlockMintAPI: "", timeout }).success, false);
    }
  });
});

const muse = settingsSchema.shape.providerMuse;
const museRegistration = {
  emailProvider: "manual" as const, omnimailDomain: "",
  icloudForwardMailbox: "", icloudAccountID: "", inviteCodes: "", defaultLang: "en-SG", defaultRegion: "SG",
  otpTimeout: { value: 180, unit: "s" as const }, sessionTTL: { value: 20, unit: "m" as const }, maxConcurrent: 2, batchMaxEmails: 20,
  falcoEnabled: false, caaEnabled: false,
};

describe("Muse provider settings", () => {
  const defaults = { useBrowser: false, browserURL: "", maxPages: 2, registration: museRegistration };

  it("normalizes legacy timeouts and never populates a saved password", () => {
    const form = registrationForm({
      ...museRegistration, otpTimeout: "0s", sessionTTL: "0s", emailProvider: "private",
      omnimailBaseURL: "", omnimailEmail: "", omnimailPasswordConfigured: true,
      gmailOAuthClientID: "sample", gmailOAuthRedirectURI: "", gmailOAuthClientSecretConfigured: true,
    });
    assert.deepEqual(Object.keys(form).sort(), Object.keys(museRegistration).sort());
    assert.equal(form.emailProvider, "icloud");
    assert.deepEqual(form.otpTimeout, { value: 3, unit: "m" });
    assert.deepEqual(form.sessionTTL, { value: 20, unit: "m" });
    assert.equal(muse.shape.registration.safeParse(form).success, true);
  });

  it("preserves browser settings when protocol mode is enabled", () => {
    const config = { ...defaults, browserURL: "http://127.0.0.1:9222", maxPages: 5 };
    assert.deepEqual(muse.parse(config), config);
    assert.equal(muse.safeParse({ ...config, useBrowser: "false" }).success, false);
  });

  it("accepts an empty, internal or public HTTPS browser URL", () => {
    for (const browserURL of ["", "http://muse-browser:9222", "http://127.0.0.1:9222", "https://browser.example.com"]) {
      assert.equal(muse.safeParse({ ...defaults, browserURL }).success, true, browserURL);
    }
  });

  it("matches the backend URL policy and page range", () => {
    for (const browserURL of ["http://browser.example.com:9222", "muse-browser:9222"]) {
      assert.equal(muse.safeParse({ ...defaults, browserURL }).success, false, browserURL);
    }
    for (const maxPages of [0, 17, 1.5]) assert.equal(muse.safeParse({ ...defaults, maxPages }).success, false);
    assert.equal(muse.safeParse({ ...defaults, maxPages: 16 }).success, true);
  });

  it("requires a login email only when entering an OmniMail password", () => {
    const edit = { identity: "", endpoint: "https://example.org", secret: "om_sk_fixture", clearSecret: false };
    assert.deepEqual(serviceBindingSchema.parse(edit), edit);
    assert.equal(omniMailRequiresEmail(edit.secret), false);
    assert.equal(omniMailRequiresEmail(" om_sk_fixture "), false);
    assert.equal(omniMailRequiresEmail(""), false);
    assert.equal(omniMailRequiresEmail("password"), true);
  });

  it("keeps service endpoints out of global edits and rejects embedded credentials", () => {
    for (const endpoint of ["https://example.org/?token=private", "https://user:pass@example.org/"]) {
      assert.equal(serviceBindingSchema.safeParse({ endpoint, identity: "", secret: "", clearSecret: false }).success, false);
    }
    const edited = muse.shape.registration.parse({ ...museRegistration, gmailOAuthClientID: "value", omnimailPassword: "synthetic" });
    assert.deepEqual(edited, museRegistration);
  });

  it("rejects invalid registration fields", () => {
    for (const invalid of [{ emailProvider: "other" }, { otpTimeout: { value: 10, unit: "s" } }, { maxConcurrent: 17 }]) {
      assert.equal(muse.shape.registration.safeParse({ ...museRegistration, ...invalid }).success, false);
    }
  });
});
