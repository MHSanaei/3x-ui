export interface RuleRow {
  key: number;
  enabled?: boolean;
  comment?: string;
  domain?: string;
  ip?: string;
  port?: string;
  sourcePort?: string;
  vlessRoute?: string;
  network?: string;
  sourceIP?: string;
  user?: string;
  inboundTag?: string;
  protocol?: string;
  attrs?: string;
  localIP?: string;
  localPort?: string;
  process?: string;
  localOS?: string;
  ruleTag?: string;
  webhook?: string;
  outboundTag?: string;
  balancerTag?: string;
  /** The disabled outbound or emptied balancer that keeps this rule out of the running config. */
  lostTarget?: string;
}
