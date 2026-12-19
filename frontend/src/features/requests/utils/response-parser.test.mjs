import assert from 'node:assert/strict';
import test from 'node:test';
import { parseResponse } from './response-parser.ts';

test('Responses reasoning uses each visible summary or falls back to reasoning text', () => {
  const { reasoning } = parseResponse({ output: [
    { type: 'reasoning', summary: [{ type: 'summary_text', text: 'one' }], content: [{ type: 'reasoning_text', text: 'hidden' }] },
    { type: 'reasoning', content: [{ type: 'reasoning_text', text: ' two' }] },
    { type: 'reasoning', encrypted_content: 'private' },
  ] });
  assert.equal(reasoning, 'one two');
});

test('Responses aliases complete each part once and preserve whitespace', () => {
  const { reasoning } = parseResponse(null, [
    { type: 'response.reasoning.delta', item_id: 'r1', delta: 'one' },
    { type: 'response.reasoning_text.done', item_id: 'r1', text: 'one ' },
    { type: 'response.reasoning.done', item_id: 'r1', text: 'one ' },
    { type: 'response.reasoning.done', item_id: 'r2', text: 'hidden' },
    { type: 'response.reasoning_summary.delta', item_id: 'r2', delta: 't' },
    { type: 'response.reasoning_summary_text.done', item_id: 'r2', text: 'two' },
    { type: 'response.reasoning_summary.done', item_id: 'r2', summary_index: 1, text: '!' },
  ]);
  assert.equal(reasoning, 'one two!');
});

test('Chat and Responses display raw custom inputs from bodies and fragments', () => {
  const call = { id: 'call', type: 'custom', custom: { name: 'edit', input: 'a\nb' } };
  const item = { type: 'custom_tool_call', id: 'i', call_id: call.id, ...call.custom };
  const chunk = (delta) => ({ choices: [{ delta: { tool_calls: [delta] } }] });
  const first = Object.freeze({ name: 'edit', input: 'a' });
  for (const result of [
    parseResponse({ choices: [{ message: { tool_calls: [call] } }] }),
    parseResponse({ output: [item] }),
    parseResponse(null, [chunk({ ...call, custom: first }), chunk({ custom: { input: '\nb' } })]),
    parseResponse(null, [
      { type: 'response.output_item.added', item: { ...item, input: '' } },
      { type: 'response.custom_tool_call_input.delta', item_id: 'i', delta: 'a' },
      { type: 'response.custom_tool_call_input.done', item_id: 'i', input: 'a\nb' },
      { type: 'response.output_item.done', item },
    ]),
  ]) {
    assert.equal(result.toolCalls.length, 1);
    assert.equal(result.toolCalls[0].id, 'call');
    assert.deepEqual(result.toolCalls[0].function, { name: 'edit', arguments: 'a\nb' });
  }
});
