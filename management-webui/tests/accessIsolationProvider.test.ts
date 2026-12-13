import { expect, test } from 'bun:test';
import { poolProviderChange, type AccountPool } from '../src/features/accessIsolation/types';

test('changing providers drops Claude-only settings and keeps the existing egress', () => {
  const pool: AccountPool = {
    id: 'test',
    name: 'Test',
    provider: 'claude',
    accounts: ['old'],
    'preserve-native-body': true,
    'caller-managed-cache': true,
    egress: { mode: 'inherit' },
  };
  const updated = { ...pool, ...poolProviderChange('codex') };
  expect(JSON.parse(JSON.stringify(updated))).toEqual({
    id: pool.id,
    name: pool.name,
    provider: 'codex',
    accounts: [],
    egress: pool.egress,
  });
});
