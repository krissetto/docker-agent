// Offline JSON Schema validation against the pinned v3.0.0-m.13 schema tree.
// Real Go sandboxlib/kit loader, spec composition, and daemon kitlaunch.Build
// checks live in tests/kit/testdata/validate-kit.go.
const assert = require('node:assert/strict');
const {execFileSync} = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');
const Ajv = require('ajv');
const addFormats = require('ajv-formats');
const yaml = require('js-yaml');

const PINNED_SPEC_VERSION = 'v3.0.0-m.13';

function resolveSchemaDir() {
  if (process.env.SPEC_SCHEMA) return process.env.SPEC_SCHEMA;
  if (process.env.SPEC_DIR) return path.join(process.env.SPEC_DIR, 'schema');
  try {
    const modCache = execFileSync('go', ['env', 'GOMODCACHE'], {encoding: 'utf8'}).trim();
    const cached = path.join(modCache, 'github.com/docker/sandbox-kit-spec', `v3@${PINNED_SPEC_VERSION}`, 'schema');
    if (fs.existsSync(path.join(cached, 'kit.schema.json'))) return cached;
  } catch {
    // Fall through to explicit error below.
  }
  throw new Error(`Set SPEC_DIR (or SPEC_SCHEMA) to the pinned sandbox-kit-spec ${PINNED_SPEC_VERSION} checkout, or populate GOMODCACHE`);
}

const schema = resolveSchemaDir();
const ajv = new Ajv({allErrors: true, strict: false});
addFormats(ajv);
function add(dir) {
  for (const entry of fs.readdirSync(dir, {withFileTypes: true})) {
    const file = path.join(dir, entry.name);
    if (entry.isDirectory()) add(file);
    else if (entry.name.endsWith('.json')) {
      ajv.addSchema(
        JSON.parse(fs.readFileSync(file, 'utf8')),
        'https://spec.invalid/schema/' + path.relative(schema, file).split(path.sep).join('/'),
      );
    }
  }
}
add(schema);
const validate = ajv.getSchema('https://spec.invalid/schema/kit.schema.json');
function valid(descriptor) {
  if (!validate(descriptor)) throw new Error(JSON.stringify(validate.errors));
  return descriptor;
}
function read(file) { return valid(yaml.load(fs.readFileSync(file, 'utf8'))); }

const workload = read('kit/async-agent.yaml');
const contextType = 'com.docker.sandbox/agent-context@2';
const acpType = 'com.docker.sandbox/acp@1';
assert.deepEqual(
  workload.capabilities.filter(c => c.type === contextType),
  [{type: contextType, optional: true, config: {filename: 'ASYNC_AGENT_KIT.md'}}],
);

// Require m.13 agent-context@2 delivery property; reject obsolete schema revisions.
const contextSchema = ajv.getSchema('https://spec.invalid/schema/capabilities/com.docker.sandbox/agent-context@2.schema.json').schema;
assert.ok(contextSchema.properties && contextSchema.properties.delivery,
  `schema ${schema} is missing agent-context@2 delivery property required by ${PINNED_SPEC_VERSION}`);
assert.equal(contextSchema.properties.delivery.default, 'progressive');
const withInline = structuredClone(workload);
withInline.capabilities.find(c => c.type === contextType).config.delivery = 'inline';
valid(withInline);

for (const name of fs.readdirSync('kit/opt-ins')) {
  read(`kit/opt-ins/${name}/${name}.yaml`);
}

// Focused negative JSON Schema checks (descriptor, agent-context@2, and acp@1).
for (const [label, mutate, pattern] of [
  ['schemaVersion', d => { d.schemaVersion = '2'; }, /schemaVersion/],
  ['kind', d => { d.kind = 'agent'; }, /kind/],
  ['unknown top-level field', d => { d.unexpectedField = true; }, /additionalProperties/],
  ['unknown capability field', d => { d.capabilities.find(c => c.type === contextType).config.unexpected = 'x'; }, /additionalProperties/],
  ['empty delivery', d => { d.capabilities.find(c => c.type === contextType).config.delivery = ''; }, /delivery/],
  ['invalid delivery', d => { d.capabilities.find(c => c.type === contextType).config.delivery = 'eager'; }, /delivery/],
  ['acp missing agent', d => { delete d.capabilities.find(c => c.type === acpType).config.agent; }, /agent/],
  ['acp missing command', d => { delete d.capabilities.find(c => c.type === acpType).config.command; }, /command/],
  ['acp empty command', d => { d.capabilities.find(c => c.type === acpType).config.command = []; }, /command|minItems/],
  ['acp invalid protocolVersion', d => { d.capabilities.find(c => c.type === acpType).config.protocolVersion = 0; }, /protocolVersion/],
  ['acp non-string env value', d => { d.capabilities.find(c => c.type === acpType).config.env.BAD = 42; }, /env|string/],
  ['acp unknown field', d => { d.capabilities.find(c => c.type === acpType).config.unexpected = true; }, /additionalProperties/],
]) {
  const broken = structuredClone(workload);
  mutate(broken);
  assert.throws(() => valid(broken), pattern, label);
}

console.log(`Schema ${schema}: 6 authored descriptors, m.13 delivery contract, and negative descriptor/context/ACP schema checks passed`);
