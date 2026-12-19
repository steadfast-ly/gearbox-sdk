// Run the HTTP guide's single TypeScript block against the live contract stack.
// Node >= 22.6 is required (type stripping); missing tools or environment fail.
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { request as httpRequest } from "node:http";
import { request as httpsRequest } from "node:https";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "../..");
const bedrockCredentials = 'bedrock="bedrock-api-key-stub!";type="bedrock-short-term"';

const formats = [
  {
    provider: "openai",
    alias: "contract-stream-openai",
    deployment: "contract-stream-openai",
    route: "/v1/chat/completions",
    tls: false,
    credentials: "",
    fault: false,
  },
  {
    provider: "anthropic",
    alias: "contract-stream-anthropic",
    deployment: "contract-stream-anthropic",
    route: "/v1/messages",
    tls: false,
    credentials: "",
    fault: true,
  },
  {
    provider: "bedrock",
    alias: "contract-stream-bedrock",
    deployment: "contract-stream-bedrock",
    route: "/model/contract-model/converse-stream",
    tls: true,
    credentials: bedrockCredentials,
    fault: false,
  },
];

function fail(message) {
  console.error(`contract-ts: ${message}`);
  process.exit(1);
}

function requireEnv(name) {
  const value = process.env[name];
  if (!value) {
    fail(`set ${name} to run the TypeScript contract example`);
  }
  return value;
}

function nodeVersion() {
  const raw = process.versions.node;
  const [major, minor] = raw.split(".").map(Number);
  if (major < 22 || (major === 22 && minor < 6)) {
    fail(`node >= 22.6 is required; found v${raw}`);
  }
  return { major, minor, raw };
}

function typeStrippingFlags({ major, minor }) {
  return major === 22 || (major === 23 && minor < 6) ? ["--experimental-strip-types"] : [];
}

function installDependencies() {
  const npm = spawnSync("npm", ["ci", "--ignore-scripts", "--no-audit", "--no-fund"], {
    cwd: here,
    encoding: "utf8",
  });
  if (npm.error) {
    fail(`npm is required to install contract/ts dependencies: ${npm.error.message}`);
  }
  if (npm.status !== 0) {
    fail(`npm ci failed:\n${npm.stdout}${npm.stderr}`);
  }
}

function extractGuideBlock() {
  const guide = join(repoRoot, "docs", "guides", "http.md");
  const markdown = readFileSync(guide, "utf8");
  const blocks = [...markdown.matchAll(/```ts\n([\s\S]*?)```/g)].map((match) => match[1]);
  if (blocks.length !== 1) {
    fail(`docs/guides/http.md must carry exactly one \`\`\`ts block; found ${blocks.length}`);
  }
  return blocks[0];
}

function getJSON(url, headers, caFile) {
  return new Promise((resolvePromise, reject) => {
    const parsed = new URL(url);
    const request = parsed.protocol === "https:" ? httpsRequest : httpRequest;
    const options = {
      method: "GET",
      headers,
    };
    if (parsed.protocol === "https:" && caFile) {
      options.ca = readFileSync(caFile);
    }
    const req = request(parsed, options, (res) => {
      const chunks = [];
      res.on("data", (chunk) => chunks.push(chunk));
      res.on("end", () => {
        const body = Buffer.concat(chunks).toString("utf8");
        if (res.statusCode !== 200) {
          reject(new Error(`GET ${url} answered ${res.statusCode}: ${body}`));
          return;
        }
        try {
          resolvePromise(JSON.parse(body));
        } catch (error) {
          reject(new Error(`GET ${url} returned invalid JSON: ${error.message}`));
        }
      });
    });
    req.on("error", reject);
    req.end();
  });
}

function runFormat(version, source, baseUrl, apiKey, stubUrl, caFile, format) {
  const script = join(here, `.call-${process.pid}-${randomUUID().slice(0, 8)}.mts`);
  writeFileSync(script, source, "utf8");
  const marker = `contract-ts-${format.provider}-${randomUUID().slice(0, 16)}`;
  const prompt = format.fault
    ? `STREAM_ERROR:${marker} ${marker} reply with one short sentence.`
    : `${marker} reply with one short sentence.`;
  const env = {
    ...process.env,
    GBX_URL: baseUrl,
    GBX_API_KEY: apiKey,
    GBX_ALIAS: format.alias,
    GBX_DELIVERY: "stream",
    GBX_PROMPT: prompt,
    GBX_IDEMPOTENCY_KEY: randomUUID(),
    NODE_EXTRA_CA_CERTS: caFile || process.env.NODE_EXTRA_CA_CERTS || "",
  };
  if (format.credentials) {
    env.GBX_CREDENTIALS = format.credentials;
  } else {
    delete env.GBX_CREDENTIALS;
  }
  if (!env.NODE_EXTRA_CA_CERTS) {
    delete env.NODE_EXTRA_CA_CERTS;
  }
  const child = spawnSync(process.execPath, [...typeStrippingFlags(version), script], {
    cwd: here,
    env,
    encoding: "utf8",
    timeout: 120_000,
  });
  rmSync(script, { force: true });
  if (child.error) {
    fail(`${format.provider}: running the guide block failed: ${child.error.message}`);
  }
  if (child.status !== 0) {
    fail(
      `${format.provider}: guide block exited ${child.status}:\n` +
        `${child.stdout}${child.stderr}`,
    );
  }
  const output = /^([^\n]*)\ncall\.end: succeeded \(charge \d+ micro-USD\)\n?$/.exec(
    child.stdout,
  );
  if (!output || output[1] !== "stub answer") {
    fail(
      `${format.provider}: stdout = ${JSON.stringify(child.stdout)}, ` +
        "want only the final answer and the call.end line",
    );
  }
  const callID = /^call id: (\S+)$/m.exec(child.stderr)?.[1];
  if (!callID) {
    fail(`${format.provider}: stderr did not print a Call id:\n${child.stderr}`);
  }
  return { marker, callID };
}

async function verifyFormat(baseUrl, apiKey, stubUrl, caFile, format, marker, callID) {
  const stub = await getJSON(`${stubUrl}/calls`, {});
  const calls = Array.isArray(stub.calls) ? stub.calls : [];
  const matching = calls.filter((call) => String(call.last_user_text || "").includes(marker));
  const wantRecords = format.fault ? 2 : 1;
  if (matching.length !== wantRecords) {
    fail(
      `${format.provider}: stub saw ${matching.length} request(s), want ${wantRecords}`,
    );
  }
  for (const record of matching) {
    if (record.route !== format.route || record.stream !== true || record.tls !== format.tls) {
      fail(
        `${format.provider}: stub route = ${record.route} stream=${record.stream} ` +
          `tls=${record.tls}, want ${format.route} stream=true tls=${format.tls}`,
      );
    }
  }

  const call = await getJSON(
    `${baseUrl}/v1/calls/${encodeURIComponent(callID)}`,
    { Authorization: `Bearer ${apiKey}` },
    caFile,
  );
  if (call.state !== "succeeded") {
    fail(`${format.provider}: read-back Call state = ${call.state}, want succeeded`);
  }
  const deployment = call.resolved?.chain?.[0]?.name;
  if (deployment !== format.deployment) {
    fail(
      `${format.provider}: dispatched Deployment = ${deployment}, want ${format.deployment}`,
    );
  }
  const attempts = Array.isArray(call.attempts) ? call.attempts : [];
  const wantAttempts = format.fault ? 2 : 1;
  if (attempts.length !== wantAttempts) {
    fail(
      `${format.provider}: Attempts = ${attempts.length}, want ${wantAttempts}`,
    );
  }
  const lastAttempt = attempts[attempts.length - 1];
  if (lastAttempt?.deployment !== format.deployment || lastAttempt?.state !== "succeeded") {
    fail(
      `${format.provider}: final Attempt = ${lastAttempt?.deployment}/${lastAttempt?.state}, ` +
        `want ${format.deployment}/succeeded`,
    );
  }
  console.log(`contract-ts: ${format.provider} call.end succeeded on ${deployment}`);
}

async function main() {
  const version = nodeVersion();
  const baseUrl = requireEnv("GEARBOX_URL").replace(/\/+$/, "");
  const apiKey = requireEnv("GEARBOX_KEY_STREAM");
  const stubUrl = requireEnv("GEARBOX_STUB_URL").replace(/\/+$/, "");
  const caFile = process.env.GEARBOX_CA_FILE || "";

  installDependencies();
  const source = extractGuideBlock();
  for (const format of formats) {
    const { marker, callID } = runFormat(
      version,
      source,
      baseUrl,
      apiKey,
      stubUrl,
      caFile,
      format,
    );
    await verifyFormat(baseUrl, apiKey, stubUrl, caFile, format, marker, callID);
  }
}

await main();
