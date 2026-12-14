import { defineConfig, defineDocs } from 'fumadocs-mdx/config';
import { metaSchema, pageSchema } from 'fumadocs-core/source/schema';
import { z } from 'zod';

// fumadocs-core 16.20.1 made `pageSchema.title` optional. Both fields are required
// here so the build fails on a page missing one (SEO, search, llms.txt, OG images).
export const docs = defineDocs({
  dir: 'content/docs',
  docs: {
    schema: pageSchema.extend({
      title: z.string({ message: 'Every doc page needs a frontmatter `title`.' }),
      description: z
        .string({ message: 'Every doc page needs a frontmatter `description`.' })
        .min(1, 'Frontmatter `description` cannot be empty.'),
    }),
    postprocess: {
      includeProcessedMarkdown: true,
    },
  },
  meta: {
    schema: metaSchema,
  },
});

export default defineConfig({
  mdxOptions: {
    // MDX options
  },
});
