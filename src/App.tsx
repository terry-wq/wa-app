import {Terminal, FolderTree, ShieldCheck, Database, Bot} from 'lucide-react';

const PROJECT_FILES = [
  'go.mod',
  '.env.example',
  'ecosystem.config.js',
  'termux-boot/start.sh',
  'scripts/setup-termux.sh',
  'scripts/build.sh',
  'scripts/update-worker.sh',
  'scripts/start-pm2.sh',
  'bin/README.md',
  'logs/README.md',
  'cmd/worker/main.go',
  'cmd/controller/main.go',
  'internal/config/config.go',
  'internal/db/sqlite.go',
  'internal/system/monitor.go',
  'internal/telegram/notifier.go',
  'internal/whatsapp/handler.go',
  'README.md',
];

export default function App() {
  return (
    <div className="min-h-screen bg-zinc-950 text-zinc-100 p-6 md:p-10 font-sans">
      <div className="max-w-4xl mx-auto space-y-8">
        <header className="border-b border-zinc-800 pb-6">
          <div className="flex items-center gap-3 text-emerald-400 text-sm font-medium mb-2">
            <Terminal className="w-4 h-4" />
            <span>Go + whatsmeow + modernc.org/sqlite + Telegram + PM2</span>
          </div>
          <h1 className="text-2xl md:text-3xl font-semibold tracking-tight">
            WA Monitor Termux (ARM64)
          </h1>
          <p className="text-zinc-400 mt-2 text-sm md:text-base">
            Todos los archivos del proyecto Go están listos en el árbol de archivos para descargarlos directamente.
          </p>
        </header>

        <section className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-4 space-y-1.5">
            <div className="flex items-center gap-2 text-emerald-400 font-medium text-sm">
              <Database className="w-4 h-4" />
              <span>SQLite sin CGo (WAL)</span>
            </div>
            <p className="text-xs text-zinc-400">
              Concurrencia segura entre procesos usando modernc.org/sqlite con journal_mode=WAL.
            </p>
          </div>
          <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-4 space-y-1.5">
            <div className="flex items-center gap-2 text-sky-400 font-medium text-sm">
              <Bot className="w-4 h-4" />
              <span>Control Remoto Telegram</span>
            </div>
            <p className="text-xs text-zinc-400">
              Comandos PM2, estadísticas, actualización remota (/actualizar) y reporte diario a las 23:55.
            </p>
          </div>
          <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-4 space-y-1.5">
            <div className="flex items-center gap-2 text-amber-400 font-medium text-sm">
              <ShieldCheck className="w-4 h-4" />
              <span>Respaldo &amp; Anti-Borrado</span>
            </div>
            <p className="text-xs text-zinc-400">
              Descarga inmediata (incluyendo ViewOnce) y reenvío automático de mensajes revocados.
            </p>
          </div>
        </section>

        <section className="rounded-lg border border-zinc-800 bg-zinc-900/40 p-5 space-y-3">
          <div className="flex items-center gap-2 text-sm font-medium text-zinc-200">
            <FolderTree className="w-4 h-4 text-emerald-400" />
            <span>Archivos incluidos en la descarga</span>
          </div>
          <ul className="grid grid-cols-1 sm:grid-cols-2 gap-2 text-xs font-mono text-zinc-300">
            {PROJECT_FILES.map((file) => (
              <li key={file} className="bg-zinc-950/70 border border-zinc-800/80 rounded px-3 py-2">
                {file}
              </li>
            ))}
          </ul>
        </section>
      </div>
    </div>
  );
}
