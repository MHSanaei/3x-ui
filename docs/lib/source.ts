import { loader } from 'fumadocs-core/source';
import { lucideIconsPlugin } from 'fumadocs-core/source/lucide-icons';
import { metaSchema, pageSchema } from 'fumadocs-core/source/schema';
import { defineDocs } from 'fumadocs-mdx/macro';
import { z } from 'zod';
import { i18n } from '@/lib/i18n';
import { openapi } from '@/lib/openapi';
import { docsContentRoute, docsImageRoute, docsRoute } from './shared';

// fumadocs-core 16.20.1 made `pageSchema.title` optional. Both fields are required
// here so the build fails on a page missing one (SEO, search, llms.txt, OG images).
const docs = defineDocs({
  dir: 'content/docs',
  docs: {
    schema: pageSchema.extend({
      title: z.string({ message: 'Every doc page needs a frontmatter `title`.' }),
      description: z
        .string({ message: 'Every doc page needs a frontmatter `description`.' })
        .min(1, 'Frontmatter `description` cannot be empty.'),
    }),
  },
  meta: {
    schema: metaSchema,
  },
});

// See https://fumadocs.dev/docs/headless/source-api for more info.
// `i18n` builds one page tree per language; untranslated pages fall back to en.
// `openapi.loaderPlugin` adds HTTP-method badges to generated API reference pages.
export const source = loader({
  i18n,
  baseUrl: docsRoute,
  source: docs.toFumadocsSource(),
  plugins: [lucideIconsPlugin(), openapi.loaderPlugin()],
});

export function getPageImage(page: (typeof source)['$inferPage']) {
  const segments = [...page.slugs, 'image.png'];

  return {
    segments,
    url: `${docsImageRoute}/${segments.join('/')}`,
  };
}

export function getPageMarkdownUrl(page: (typeof source)['$inferPage']) {
  const segments = [...page.slugs, 'content.md'];

  return {
    segments,
    url: `${docsContentRoute}/${segments.join('/')}`,
  };
}

export async function getLLMText(page: (typeof source)['$inferPage']) {
  const processed = await page.data.getText('processed');

  return `# ${page.data.title} (${page.url})

${processed}`;
}
