import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { providersDataSchema } from './providers.schema.ts';

const providersJsonPath = join(import.meta.dirname, 'providers.json');

function formatIssue(issue) {
  const path = issue.path.length > 0 ? issue.path.join('.') : '<root>';
  return `  ${path}: ${issue.message}`;
}

test('bundled providers.json matches providersDataSchema', () => {
  const raw = JSON.parse(readFileSync(providersJsonPath, 'utf8'));
  const result = providersDataSchema.safeParse(raw);

  if (!result.success) {
    const issues = result.error.issues;
    const shown = issues.slice(0, 10).map(formatIssue).join('\n');
    const rest = issues.length > 10 ? `\n  ... and ${issues.length - 10} more` : '';
    assert.fail(
      `providers.json (synced by scripts/sync/sync-model-developers.js) no longer matches the schema that providers.ts parses at import time.\nUpdate providers.schema.ts to accept the new shape:\n${shown}${rest}`
    );
  }

  assert.ok(Object.keys(result.data.providers).length > 0, 'bundled providers.json must contain at least one provider');
  for (const [provider, data] of Object.entries(result.data.providers)) {
    const modelIDs = data.models.map((model) => model.id);
    assert.equal(new Set(modelIDs).size, modelIDs.length, `${provider} must not contain duplicate model IDs`);
  }
});

test('GPT-6.1 Sol and Astra modes preserve official prices across both catalogs', () => {
  const frontend = providersDataSchema.parse(JSON.parse(readFileSync(providersJsonPath, 'utf8')));
  const backend = JSON.parse(
    readFileSync(join(import.meta.dirname, '../../../../../internal/server/biz/catalogdata/providers.json'), 'utf8')
  );
  const sol = frontend.providers.openai.models.find((model) => model.id === 'gpt-6.1-sol');
  assert.ok(sol);
  assert.deepEqual(sol.reasoning_options[0].values, ['low', 'medium', 'high', 'xhigh', 'max']);
  assert.equal(sol.cost.input, 2);
  assert.equal(sol.cost.cache_read, 0.1);
  assert.equal(sol.cost.cache_write, 2.5);
  assert.equal(sol.cost.output, 10);
  assert.equal(sol.cost.tiers[0].tier.size, 272000);
  assert.equal(sol.experimental.modes.fast.cost.tiers[0].output, 30);
  assert.deepEqual(sol.limit, { context: 1050000, input: 922000, output: 128000 });
  assert.equal(sol.experimental.modes.ultrafast.provider.body.service_tier, 'ultrafast');
  assert.deepEqual(sol.experimental.modes.ultrafast.cost, {
    input: 12,
    cache_read: 0.6,
    cache_write: 15,
    output: 60,
    tiers: [{ input: 24, cache_read: 1.2, cache_write: 30, output: 90, tier: { size: 272000, type: 'context' } }],
  });
  const astra = frontend.providers.openai.models.find((model) => model.id === 'gpt-6-astra');
  assert.equal(astra.experimental.modes.ultrafast.provider.body.service_tier, 'ultrafast');
  assert.equal(astra.experimental.modes.ultrafast.cost.input, 60);
  assert.equal(astra.experimental.modes.ultrafast.cost.tiers[0].output, 450);
  for (const model of [sol, astra]) {
    const source = backend.providers.openai.models.find((entry) => entry.id === model.id);
    assert.deepEqual(
      model,
      providersDataSchema.parse({ providers: { openai: { ...backend.providers.openai, models: [source] } } }).providers.openai.models[0]
    );
  }
});

test('GPT-6.1 Terra keeps its own reasoning, limits and Standard/Fast prices', () => {
  const front = JSON.parse(readFileSync(providersJsonPath, 'utf8'));
  const back = JSON.parse(readFileSync(join(import.meta.dirname, '../../../../../internal/server/biz/catalogdata/providers.json'), 'utf8'));
  const terra = front.providers.openai.models.find((model) => model.id === 'gpt-6.1-terra');
  assert.deepEqual(terra, back.providers.openai.models.find((model) => model.id === terra.id));
  assert.deepEqual(terra.reasoning_options[0].values, ['none', 'low', 'medium', 'high', 'xhigh', 'max']);
  assert.deepEqual(terra.limit, { context: 1050000, input: 922000, output: 128000 });
  assert.equal(terra.cost.input, 1);
  assert.equal(terra.cost.cache_read, 0.05);
  assert.equal(terra.cost.cache_write, 1.25);
  assert.equal(terra.cost.output, 5);
  assert.deepEqual(terra.cost.tiers, [{ cache_read: 0.1, cache_write: 2.5, input: 2, output: 7.5, tier: { size: 272000, type: 'context' } }]);
  assert.equal(terra.experimental.modes.fast.cost.input, 2);
  assert.equal(terra.experimental.modes.fast.cost.tiers[0].output, 15);
  assert.equal(terra.experimental.modes.ultrafast, undefined);
});

test('GPT-6.3 Astra advertises only Fast and matches both sync sources', () => {
  const findAstra = (models) => models.find((model) => model.id === 'gpt-6.3-astra');
  const readCatalog = (path) => JSON.parse(readFileSync(join(import.meta.dirname, '../../../../..', path), 'utf8'));
  const astra = findAstra(JSON.parse(readFileSync(providersJsonPath, 'utf8')).providers.openai.models);
  assert.deepEqual(astra, findAstra(readCatalog('internal/server/biz/catalogdata/providers.json').providers.openai.models));
  const { extra_capabilities, ...source } = astra;
  assert.ok(extra_capabilities.reasoning.supported);
  for (const file of ['scripts/sync/models.json', 'internal/server/biz/catalogdata/models.json']) {
    assert.deepEqual(source, findAstra(readCatalog(file).openai));
  }
  assert.deepEqual(astra.limit, { context: 1050000, input: 922000, output: 128000 });
  assert.deepEqual(astra.modalities, { input: ['text', 'image', 'audio'], output: ['text'] });
  assert.deepEqual(Object.keys(astra.experimental.modes), ['fast']);
  const fast = astra.experimental.modes.fast;
  assert.equal(fast.provider.body.service_tier, 'fast');
  assert.deepEqual(fast.cost, {
    input: 16, output: 80, cache_read: 0.8, cache_write: 20,
    tiers: [{ input: 32, output: 120, cache_read: 1.6, cache_write: 40, tier: { size: 272000, type: 'context' } }],
  });
});
