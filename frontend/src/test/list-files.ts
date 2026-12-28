import { readdirSync, statSync } from 'node:fs';
import { join } from 'node:path';

interface ListFilesOptions {
  extensions: string[];
  skipDir?: (dir: string) => boolean;
}

export function listFiles(dir: string, options: ListFilesOptions): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    if (statSync(path).isDirectory())
      return options.skipDir?.(path) ? [] : listFiles(path, options);
    return options.extensions.some((extension) => name.endsWith(extension)) ? [path] : [];
  });
}
