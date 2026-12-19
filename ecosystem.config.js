const path = require("path");

const PROJECT_DIR = __dirname;
const HOME_DIR = process.env.HOME || "/data/data/com.termux/files/home";
const PREFIX_DIR = process.env.PREFIX || "/data/data/com.termux/files/usr";
const PNPM_HOME = process.env.PNPM_HOME || path.join(HOME_DIR, ".local", "share", "pnpm");
const TERMUX_PATH = `${PNPM_HOME}:${PREFIX_DIR}/bin:${HOME_DIR}/go/bin:${process.env.PATH || ""}`;

module.exports = {
  apps: [
    {
      name: "wa-worker",
      script: path.join(PROJECT_DIR, "bin", "wa-worker"),
      cwd: PROJECT_DIR,
      interpreter: "none",
      exec_mode: "fork",
      instances: 1,
      autorestart: true,
      watch: false,
      max_memory_restart: "350M",
      min_uptime: "10s",
      max_restarts: 20,
      restart_delay: 5000,
      kill_timeout: 8000,
      out_file: path.join(PROJECT_DIR, "logs", "wa-worker-out.log"),
      error_file: path.join(PROJECT_DIR, "logs", "wa-worker-err.log"),
      merge_logs: true,
      time: true,
      env: {
        PNPM_HOME: PNPM_HOME,
        PATH: TERMUX_PATH,
        TZ: "America/Mexico_City",
      },
    },
    {
      name: "tg-controller",
      script: path.join(PROJECT_DIR, "bin", "tg-controller"),
      cwd: PROJECT_DIR,
      interpreter: "none",
      exec_mode: "fork",
      instances: 1,
      autorestart: true,
      watch: false,
      max_memory_restart: "150M",
      min_uptime: "10s",
      max_restarts: 20,
      restart_delay: 5000,
      kill_timeout: 5000,
      out_file: path.join(PROJECT_DIR, "logs", "tg-controller-out.log"),
      error_file: path.join(PROJECT_DIR, "logs", "tg-controller-err.log"),
      merge_logs: true,
      time: true,
      env: {
        PNPM_HOME: PNPM_HOME,
        PATH: TERMUX_PATH,
        TZ: "America/Mexico_City",
      },
    },
  ],
};
