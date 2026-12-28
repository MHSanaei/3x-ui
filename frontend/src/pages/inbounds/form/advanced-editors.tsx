import { useEffect, useRef, useState } from 'react';
import { useFormContext, useWatch } from 'react-hook-form';

import { flattenXhttpExtra } from '@/schemas/protocols/stream/xhttp';
import { JsonEditor } from '@/components/form';
import {
  pruneEmpty,
  normalizeSniffing,
  normalizeClients,
  dropLegacyOptionalEmpties,
} from '@/lib/xray/inbound-form-adapter';
import { SniffingSchema, type Sniffing } from '@/schemas/primitives/sniffing';

function normalizeAdvancedStream(stream: unknown): unknown {
  if (!stream || typeof stream !== 'object' || !('xhttpSettings' in stream)) return stream;
  const xhttp = stream.xhttpSettings;
  if (!xhttp || typeof xhttp !== 'object' || Array.isArray(xhttp)) return stream;
  const flat = flattenXhttpExtra(xhttp as Record<string, unknown>);
  if (flat.xmux) flat.enableXmux = true;
  return { ...stream, xhttpSettings: flat };
}

// The "All" editor shows disabled sniffing as a bare { enabled: false }. The lists it hides are
// still the operator's, so only a list removed while it was shown counts as removed.
function restoreHiddenSniffing(typed: object, held: Sniffing | undefined): object {
  const bare = 'enabled' in typed && Object.keys(typed).length === 1;
  if (!bare || !held) return typed;
  if (!typed.enabled) return { ...held, enabled: false };
  return held.enabled ? typed : { ...SniffingSchema.parse({}), ...held, enabled: true };
}

/*
 * Sub-editor for one slice of the form (settings, streamSettings, sniffing).
 * Holds a local text buffer so the user can type freely; on every keystroke
 * we try to JSON.parse and forward the result to form state. Invalid JSON
 * is held in the buffer until the next valid moment — no panic on partial
 * input. The buffer seeds once on mount; the modal's destroyOnHidden makes
 * each open a fresh editor instance, so we don't need to re-sync on outer
 * form changes.
 */
export function AdvancedSliceEditor({
  path,
  wrapKey,
  minHeight,
  maxHeight,
}: {
  path: string;
  /*
   * When set, the editor wraps the inner value with `{ [wrapKey]: ... }` so
   * the JSON the user sees matches the wire shape's slice envelope (e.g.
   * `{ "settings": { ... } }`). Edits unwrap the outer key before writing
   * back to the form. Mirrors the legacy modal's wrappedConfigValue.
   */
  wrapKey?: string;
  minHeight?: string;
  maxHeight?: string;
}) {
  const { control, getValues, setValue } = useFormContext();

  const serialize = (value: unknown): string => {
    const inner = value ?? {};
    return JSON.stringify(wrapKey ? { [wrapKey]: inner } : inner, null, 2);
  };

  const watched = useWatch({ control, name: path });
  const [text, setText] = useState(() => serialize(getValues(path)));
  const lastEmitRef = useRef(text);

  useEffect(() => {
    const formStr = serialize(watched);
    if (formStr === lastEmitRef.current) return;
    setText(formStr);
    lastEmitRef.current = formStr;
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [watched, wrapKey]);

  return (
    <JsonEditor
      value={text}
      minHeight={minHeight}
      maxHeight={maxHeight}
      onChange={(next) => {
        setText(next);
        try {
          const parsed = JSON.parse(next);
          const toWrite =
            wrapKey && parsed && typeof parsed === 'object' && !Array.isArray(parsed)
              ? ((parsed as Record<string, unknown>)[wrapKey] ?? {})
              : parsed;
          const value = path === 'streamSettings' ? normalizeAdvancedStream(toWrite) : toWrite;
          setValue(path, value);
          lastEmitRef.current = serialize(value);
        } catch {
          /* invalid JSON; keep buffer, don't push to form */
        }
      }}
    />
  );
}

function sameJsonValue(left: unknown, right: unknown): boolean {
  if (Object.is(left, right)) return true;
  if (Array.isArray(left) || Array.isArray(right)) {
    return (
      Array.isArray(left) &&
      Array.isArray(right) &&
      left.length === right.length &&
      left.every((item, index) => sameJsonValue(item, right[index]))
    );
  }
  if (!left || !right || typeof left !== 'object' || typeof right !== 'object') return false;
  const a = left as Record<string, unknown>;
  const b = right as Record<string, unknown>;
  const keys = Object.keys(a);
  return (
    keys.length === Object.keys(b).length &&
    keys.every((key) => key in b && sameJsonValue(a[key], b[key]))
  );
}

function updateTagOnly(raw: string, canonical: string): string | null {
  let expected: Record<string, unknown>;
  try {
    expected = JSON.parse(canonical) as Record<string, unknown>;
    if (typeof expected.tag !== 'string') return null;
  } catch {
    return null;
  }
  for (const match of raw.matchAll(/("tag"\s*:\s*)("(?:\\.|[^"\\])*")/g)) {
    const start = match.index + match[1].length;
    const candidate =
      raw.slice(0, start) + JSON.stringify(expected.tag) + raw.slice(start + match[2].length);
    try {
      if (sameJsonValue(JSON.parse(candidate), expected)) return candidate;
    } catch {
      // Invalid intermediate buffers are replaced with the form's canonical JSON.
    }
  }
  return null;
}

/*
 * The "All" editor shows the full inbound JSON in one editor: top-level
 * connection fields plus the three nested sub-objects (settings,
 * streamSettings, sniffing). Edits round-trip back to the form's slices,
 * mirroring the legacy modal's setAdvancedAllValue behavior. Reactivity
 * works the same way as AdvancedSliceEditor: useWatch on the slices we
 * care about, lastEmitRef as the "we wrote this" guard.
 */
export function AdvancedAllEditor({
  streamEnabled,
  sniffingEnabled,
}: {
  streamEnabled: boolean;
  sniffingEnabled: boolean;
}) {
  const { control, getValues, setValue } = useFormContext();
  const wListen = useWatch({ control, name: 'listen' });
  const wPort = useWatch({ control, name: 'port' });
  const wProtocol = useWatch({ control, name: 'protocol' });
  const wTag = useWatch({ control, name: 'tag' });
  const wSettings = useWatch({ control, name: 'settings' });
  const wSniffing = useWatch({ control, name: 'sniffing' });
  const wStream = useWatch({ control, name: 'streamSettings' });

  const serialize = () => {
    const current = getValues();
    /*
     * Apply the same prune/normalize as the wire payload so the JSON
     * shown here is what the panel actually POSTs (no empty defaults,
     * disabled sniffing as { enabled: false }, finalmask dropped when
     * there are no masks).
     */
    const settingsView = (pruneEmpty(current.settings ?? {}) ?? {}) as Record<string, unknown>;
    if (typeof current.protocol === 'string' && Array.isArray(settingsView.clients)) {
      settingsView.clients = normalizeClients(current.protocol, settingsView.clients);
    }
    const streamView = streamEnabled
      ? ((pruneEmpty(current.streamSettings ?? {}) ?? {}) as Record<string, unknown>)
      : undefined;
    dropLegacyOptionalEmpties(settingsView, streamView);
    const out: Record<string, unknown> = {
      listen: current.listen ?? '',
      port: current.port ?? 0,
      protocol: current.protocol ?? '',
      tag: current.tag ?? '',
      settings: settingsView,
    };
    if (sniffingEnabled) {
      out.sniffing = normalizeSniffing(current.sniffing as Parameters<typeof normalizeSniffing>[0]);
    }
    if (streamView) out.streamSettings = streamView;
    return JSON.stringify(out, null, 2);
  };

  const [text, setText] = useState(serialize);
  const lastEmitRef = useRef(text);

  useEffect(() => {
    const formStr = serialize();
    if (formStr === lastEmitRef.current) return;
    setText((previous) => updateTagOnly(previous, formStr) ?? formStr);
    lastEmitRef.current = formStr;
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [
    wListen,
    wPort,
    wProtocol,
    wTag,
    wSettings,
    wSniffing,
    wStream,
    streamEnabled,
    sniffingEnabled,
  ]);

  return (
    <JsonEditor
      value={text}
      minHeight="340px"
      maxHeight="560px"
      onChange={(next) => {
        setText(next);
        let parsed: Record<string, unknown>;
        try {
          parsed = JSON.parse(next) as Record<string, unknown>;
        } catch {
          return;
        }
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return;
        // Tsubasa is opt-in through the protocol picker, which disables the new inbound.
        if (parsed.protocol === 'tsubasa') {
          setText(serialize());
          return;
        }
        if (typeof parsed.listen === 'string') setValue('listen', parsed.listen);
        if (typeof parsed.port === 'number' && Number.isFinite(parsed.port)) {
          setValue('port', parsed.port);
        }
        if (typeof parsed.protocol === 'string') setValue('protocol', parsed.protocol);
        if (typeof parsed.tag === 'string') setValue('tag', parsed.tag);
        if (parsed.settings && typeof parsed.settings === 'object') {
          setValue('settings', parsed.settings);
        }
        if (sniffingEnabled && parsed.sniffing && typeof parsed.sniffing === 'object') {
          setValue('sniffing', restoreHiddenSniffing(parsed.sniffing, getValues('sniffing')));
        }
        if (streamEnabled && parsed.streamSettings && typeof parsed.streamSettings === 'object') {
          parsed.streamSettings = normalizeAdvancedStream(parsed.streamSettings);
          setValue('streamSettings', parsed.streamSettings);
        }
        const canonical = serialize();
        lastEmitRef.current = canonical;
        if (!sameJsonValue(parsed, JSON.parse(canonical))) setText(canonical);
      }}
    />
  );
}
