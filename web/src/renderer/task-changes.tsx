import { useEffect, useState } from 'react'
import { ChevronDown, FileDiff } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import type { RuntimeClient } from './runtime'
import { btnPlain, cn, subtleCard } from './ui'

interface TaskFile {
  path: string
  kind: 'modified' | 'created' | 'mixed'
  added: number
  removed: number
  truncated?: boolean
  omitted?: 'mixed' | 'size' | 'budget' | 'binary'
  lines?: Array<{ kind: 'added' | 'removed' | 'context'; oldLine: number; newLine: number; text: string }>
}

interface Page {
  executionId: string
  status: string
  files: TaskFile[]
  unverified?: boolean
  next?: string
}

export function TaskChanges({ client, sessionId, initialId }: {
  client: RuntimeClient
  sessionId: string
  initialId?: string
}) {
  const { t } = useTranslation()
  const [query, setQuery] = useState<{ id: string; cursors: string[] } | null>(
    initialId === undefined ? null : { id: initialId, cursors: [] },
  )
  const [page, setPage] = useState<Page | null>(null)
  const [error, setError] = useState(false)
  useEffect(() => {
    setPage(null)
    setError(false)
    if (!query) return
    let current = true
    void client.request<Page>('turn.changes', {
      sessionId, executionId: query.id, after: query.cursors.at(-1),
    }).then((result) => {
      if (current) setPage(result)
    }, () => {
      if (current) setError(true)
    })
    return () => { current = false }
  }, [client, sessionId, query])

  return (
    <section className={cn('flex min-w-0 flex-col gap-2 p-3 text-[12px]', subtleCard, 'bg-canvas')}>
      <button type="button" className="flex items-center gap-2 font-semibold text-ink" aria-expanded={!!query}
        onClick={() => setQuery(query ? null : { id: '', cursors: [] })}>
        <FileDiff size={14} />{t('Task changes')}
        <ChevronDown size={14} className={cn('ml-auto', query && 'rotate-180')} />
      </button>
      {query && <>
        <p className="m-0 text-ink-muted">{t('Built-in workspace file writes only. Shell and child tasks excluded.')}</p>
        {error && <div className="text-danger" role="alert">{t('Could not load task changes.')}</div>}
        {!page && !error && <div role="status">{t('Loading…')}</div>}
        {page && <>
          {page.executionId && <div className="break-all text-ink-muted">{t(page.status)} · <code>{page.executionId}</code></div>}
          {page.unverified && <div className="text-danger">{t('Some writes are unverified.')}</div>}
          {!page.files.length && <div>{t('No recorded net changes.')}</div>}
          {page.files.map((file) => (
            <details key={file.path} className="min-w-0">
              <summary className="cursor-pointer break-all font-mono text-ink">
                <bdi>{file.path}</bdi>{' '}
                {file.kind === 'created' && <span className="text-ok">{t('Created')} </span>}
                {file.omitted ? <span className="text-ink-muted">{
                  file.omitted === 'mixed' ? t('Mixed sources') : file.omitted === 'binary' ? t('Binary file') :
                  file.omitted === 'budget' ? t('Task preview budget reached') : t('File exceeds preview limit')
                }</span> : <><span className="text-ok">+{file.added}</span> <span className="text-danger">−{file.removed}</span></>}
                {file.truncated && <span className="text-ink-muted"> · {t('Preview truncated')}</span>}
              </summary>
              {file.lines?.length ? <pre className="my-2 max-h-80 overflow-auto rounded bg-muted p-2 font-mono text-[11px]">{file.lines.map((line, index) => (
                <span className={cn('block', line.kind === 'added' && 'text-ok', line.kind === 'removed' && 'text-danger')} key={index}>
                  {String(line.oldLine || '').padStart(5)} {String(line.newLine || '').padStart(5)} {line.kind === 'added' ? '+' : line.kind === 'removed' ? '-' : ' '} {line.text}
                </span>
              ))}</pre> : null}
            </details>
          ))}
        </>}
        <div className="flex flex-wrap gap-1">
          {!!query.cursors.length && <button className={btnPlain} onClick={() => setQuery({ id: query.id, cursors: query.cursors.slice(0, -1) })}>{t('Previous page')}</button>}
          {page?.next && <button className={btnPlain} onClick={() => setQuery({ id: page.executionId, cursors: [...query.cursors, page.next!] })}>{t('Next page')}</button>}
          <button className={btnPlain} onClick={() => setQuery({ id: query.id, cursors: [] })}>{t('Refresh')}</button>
          {query.id && <button className={btnPlain} onClick={() => setQuery({ id: '', cursors: [] })}>{t('Latest task')}</button>}
        </div>
      </>}
    </section>
  )
}
