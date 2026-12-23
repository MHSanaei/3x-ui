import { useCallback, useState } from 'react';

// For editors that keep their own copy of `value`: the revision grows only when someone else
// changed it, so keying the editor by it reloads the copy without disturbing the user's typing.
export function useExternalRevision(value: unknown) {
  const current = JSON.stringify([value]);
  const [state, setState] = useState({ seen: current, awaitingEcho: false, revision: 0 });

  if (state.awaitingEcho || current !== state.seen) {
    // The render that follows an emit carries its echo, even one the parent normalized.
    setState({
      seen: current,
      awaitingEcho: false,
      revision: state.awaitingEcho ? state.revision : state.revision + 1,
    });
  }

  const noteEmit = useCallback(() => {
    setState((prev) => ({ ...prev, awaitingEcho: true }));
  }, []);

  return { revision: state.revision, noteEmit };
}
