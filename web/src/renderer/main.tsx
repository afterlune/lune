import { createRoot } from 'react-dom/client'
import { I18nextProvider } from 'react-i18next'
import i18n from './i18n'
import WebApp from './workbench'
import { applyTheme, loadTheme } from './theme'
import './styles.css'

void loadTheme().then((theme) => {
  applyTheme(theme)
  createRoot(document.getElementById('root')!).render(
    <I18nextProvider i18n={i18n}>
      <WebApp theme={theme} />
    </I18nextProvider>,
  )
})
