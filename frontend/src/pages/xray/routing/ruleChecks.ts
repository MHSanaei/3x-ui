import type { RuleFormValues } from '@/schemas/xray';

export interface RuleProblem {
  field: 'conditions' | keyof RuleFormValues;
  message: string;
}

const PORT_FIELDS = ['port', 'sourcePort', 'localPort', 'vlessRoute'] as const;

// The panel rebuilds the rules under these tags on every save (xray_setting_dns_routing.go).
const MANAGED_RULE_TAG = /^xui-dns-allow(-\d+)?$/;

const CONDITION_KEYS = new Set([
  'domain',
  'domains',
  'ip',
  'port',
  'sourceport',
  'localport',
  'vlessroute',
  'network',
  'sourceip',
  'source',
  'localip',
  'user',
  'inboundtag',
  'protocol',
  'process',
  'localos',
  'attrs',
]);

function hasCondition(rule: Record<string, unknown>): boolean {
  return Object.keys(rule).some((key) => CONDITION_KEYS.has(key.toLowerCase()));
}

function isPort(value: string): boolean {
  return /^(0|[1-9]\d*)$/.test(value) && Number(value) <= 65535;
}

function isPortList(value: string): boolean {
  return value
    .split(',')
    .map((part) => part.trim())
    .filter(Boolean)
    .every((part) => part.includes('env:') || part.split('-', 2).every(isPort));
}

// The core takes any text and then fails one request per connection, so this is stricter.
function isWebhookUrl(value: string): boolean {
  if (/^@@?[^@:]+(:\/.*)?$/.test(value) || /^\/[^:]+(:\/.*)?$/.test(value)) return true;
  if (!/^https?:\/\//i.test(value)) return false;
  try {
    return new URL(value).hostname !== '';
  } catch {
    return false;
  }
}

export function findRuleProblems(
  values: RuleFormValues,
  rule: Record<string, unknown>,
  context: { storedRuleTag: string; takenRuleTags: string[] },
): RuleProblem[] {
  const problems: RuleProblem[] = [];
  if (!values.outboundTag && !values.balancerTag) {
    problems.push({ field: 'outboundTag', message: 'pages.xray.ruleForm.targetRequired' });
  }
  for (const field of PORT_FIELDS) {
    if (!isPortList(values[field])) {
      problems.push({ field, message: 'pages.xray.ruleForm.portInvalid' });
    }
  }
  const ruleTag = values.ruleTag.trim();
  if (ruleTag && context.takenRuleTags.includes(ruleTag)) {
    problems.push({ field: 'ruleTag', message: 'pages.xray.ruleForm.ruleTagTaken' });
  } else if (ruleTag !== context.storedRuleTag && MANAGED_RULE_TAG.test(ruleTag)) {
    problems.push({ field: 'ruleTag', message: 'pages.xray.ruleForm.ruleTagReserved' });
  }
  const webhookUrl = values.webhookUrl.trim();
  if (webhookUrl && !isWebhookUrl(webhookUrl)) {
    problems.push({ field: 'webhookUrl', message: 'pages.xray.ruleForm.webhookInvalid' });
  }
  if (!hasCondition(rule)) {
    problems.push({ field: 'conditions', message: 'pages.xray.ruleForm.conditionRequired' });
  }
  return problems;
}
