import assert from 'node:assert/strict';
import test from 'node:test';

import {
  endpointWrite,
  hasCredentials,
  looksLikeAddress,
  rolesChanged,
  rolesOf,
} from '../src/endpoint.ts';

const form = {
  name: 'voron',
  address: 'printer.local',
  unitUid: '',
  vendor: '',
  model: '',
  apiKey: '',
};

await test('a new endpoint is created only if its name is unused', () => {
  const request = endpointWrite(form);
  assert.equal(request.path.name, 'voron');
  assert.deepEqual(request.header, { 'If-None-Match': '*' });
  assert.equal(request.body.address, 'printer.local');
});

await test('unchanged hardware roles do not require a save', () => {
  const options = {
    chamber_object: 'temperature_sensor Chamber',
    unit_uid: 'voron',
  };
  assert.equal(rolesChanged(options, rolesOf(options)), false);
  assert.equal(
    rolesChanged(options, { ...rolesOf(options), chamber_object: 'none' }),
    true,
  );
  assert.equal(rolesChanged(undefined, rolesOf(undefined)), false);
});

await test('correcting a created endpoint uses its version and the same name', () => {
  const request = endpointWrite(
    { ...form, name: 'other', address: 'fixed.local' },
    { name: 'voron', version: 'v2' },
  );
  assert.equal(request.path.name, 'voron');
  assert.deepEqual(request.header, { 'If-Match': '"v2"' });
  assert.equal(request.body.address, 'fixed.local');
  assert.equal(request.body.options.unit_uid, 'voron');
});

await test('an address with a user name or password is not accepted', () => {
  for (const address of [
    'http://user:secret@printer.local:7125',
    'user:secret@printer.local:7125',
    'user@printer.local',
    'ws://user@[::1]:7125',
  ]) {
    assert.equal(hasCredentials(address), true, address);
    assert.equal(looksLikeAddress(address), false, address);
  }
});

await test('an at sign after the host is not a user name', () => {
  for (const address of [
    'printer.local',
    'printer.local:7125',
    'http://printer.local:7125/proxy/@moonraker',
    'https://printer.local/path?next=a@b',
    '[::1]:7125',
  ]) {
    assert.equal(hasCredentials(address), false, address);
    assert.equal(looksLikeAddress(address), true, address);
  }
});

await test('an API key is sent as the api_key option only when one is typed', () => {
  assert.equal('api_key' in endpointWrite(form).body.options, false);
  assert.equal(
    endpointWrite({ ...form, apiKey: '  k3y  ' }).body.options.api_key,
    'k3y',
  );
});
