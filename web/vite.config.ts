import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vite'
import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'

const currentDirectory = dirname(fileURLToPath(import.meta.url))

export default defineConfig({
  root: resolve(currentDirectory, 'src'),
  base: './',
  plugins: [tailwindcss(), react()],
  resolve: { alias: { '@': resolve(currentDirectory, 'src') } },
  build: {
    outDir: resolve(currentDirectory, 'dist'),
    emptyOutDir: true,
    // Retain the parser and syntax tables in cache across UI-only edits.
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'react', test: /node_modules\/(react|react-dom|scheduler)\// },
            { name: 'locale', test: /(?:src\/i18n\/locales\/|node_modules\/(?:i18next|react-i18next)\/)/ },
            { name: 'highlight', test: /node_modules\/(highlight.js|lowlight|rehype-highlight)\// },
            { name: 'markdown', test: /node_modules\/(react-markdown|remark-|micromark|mdast-|hast-|unist-|unified)/ },
          ],
        },
      },
    },
  },
})
