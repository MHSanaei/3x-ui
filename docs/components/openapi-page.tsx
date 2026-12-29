'use client';

import type { ComponentProps } from 'react';
import { createOpenAPIPage } from 'fumadocs-openapi/ui';

const Page = createOpenAPIPage();

// The component used by the generated API reference MDX pages. The spec is English in
// every locale, and an RTL base direction would show `/panel/api` as `panel/api/`.
export function OpenAPIPage(props: ComponentProps<typeof Page>) {
  return (
    <div lang="en" dir="ltr">
      <Page {...props} />
    </div>
  );
}
