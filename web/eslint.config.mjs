import nextPlugin from 'eslint-config-next';

const config = [
  ...nextPlugin,
  {
    ignores: ['.next/**', 'out/**', 'node_modules/**'],
  },
  {
    // The server's content security policy allows no style in the page.
    files: ['src/**/*.tsx'],
    rules: {
      'no-restricted-syntax': ['error', { selector: "JSXAttribute[name.name='style']", message: 'The content security policy blocks style attributes; use a class.' }],
    },
  },
];

export default config;
