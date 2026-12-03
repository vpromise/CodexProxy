import { expect, test } from 'bun:test';
import { resolvePlanTier } from '@/utils/quota';
import { resolveClaudePlanType } from '@/features/quota/providers/claude/data';

test('uses the flagship badge only for Pro 500', () => {
  expect(resolvePlanTier(' ProMax ')).toBe('elite');
  for (const plan of ['pro', 'prolite']) expect(resolvePlanTier(plan)).toBe('premium');
  for (const plan of ['plus', 'team', 'free', null, '']) expect(resolvePlanTier(plan)).toBe('plain');
});

test('resolves the personal Claude tier in the current organization', () => {
  const account = { has_claude_max: true, has_claude_pro: true };
  for (const [tier, expected] of [
    ['default_claude_max_5x', 'plan_max'],
    ['default_claude_max_20x', 'plan_ultra'],
    ['default_claude_ultra', 'plan_ultra'],
    ['unrecognized', 'plan_unknown'],
  ]) {
    expect(resolveClaudePlanType({ account, organization: { rate_limit_tier: tier } })).toBe(expected);
  }
  expect(resolveClaudePlanType({ account: { has_claude_pro: true } })).toBe('plan_pro');
  expect(resolveClaudePlanType({ account: { has_claude_ultra: true } })).toBe('plan_ultra');
  expect(resolveClaudePlanType({ account, organization: {
    organization_type: 'claude_team', subscription_status: 'active', rate_limit_tier: 'default_claude_max_20x',
  } })).toBe('plan_team');
});
