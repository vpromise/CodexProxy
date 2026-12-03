import { normalizePlanType } from './parsers';

/** Map Codex plan tiers to badge styles. */
export type CodexPlanTier = 'elite' | 'premium' | 'plain';

export function resolvePlanTier(planType: string | null | undefined): CodexPlanTier {
  switch (normalizePlanType(planType)) {
    case 'promax':
      return 'elite';
    case 'pro':
    case 'prolite':
      return 'premium';
    default:
      return 'plain';
  }
}
