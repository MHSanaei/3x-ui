export interface OutboundTagOption {
  value: string;
  label: string;
  disabled?: boolean;
}

/** A disabled outbound stays readable where it is already selected, but cannot be picked anew. */
export function outboundTagOptions(
  tags: readonly string[],
  disabledTags: { has(tag: string): boolean } | undefined,
  disabledLabel: string,
): OutboundTagOption[] {
  return tags.map((tag) =>
    disabledTags?.has(tag)
      ? { value: tag, label: `${tag} (${disabledLabel})`, disabled: true }
      : { value: tag, label: tag },
  );
}
