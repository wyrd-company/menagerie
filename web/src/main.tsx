import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "./styles/base.css";
import "./styles/shell.css";
import "./styles/register.css";
import "./styles/console.css";
import "./styles/forms.css";
import "./styles/policies.css";
import "./styles/templates.css";
import "./styles/hosts.css";
import "./styles/moves.css";
import { App } from "./App.tsx";

const root = document.getElementById("root");
if (!root) throw new Error("missing #root");
createRoot(root).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
