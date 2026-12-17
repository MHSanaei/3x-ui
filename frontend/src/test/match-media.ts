// jsdom's MediaQueryList keeps its methods on the prototype and brand-checks `this`, so it
// cannot be spread or subclassed: proxy it and bind each method to the real list.
export function withMatches(list: MediaQueryList, matches: boolean): MediaQueryList {
  return new Proxy(list, {
    get(target, prop) {
      if (prop === 'matches') return matches;
      const value = Reflect.get(target, prop, target);
      return typeof value === 'function' ? value.bind(target) : value;
    },
  });
}
