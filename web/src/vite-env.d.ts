/// <reference types="svelte" />
/// <reference types="vite/client" />

interface Window {
  turnstile?: {
    render: (
      container: string | HTMLElement,
      options: {
        sitekey: string;
        action?: string;
        execution?: 'render' | 'execute';
        appearance?: 'always' | 'execute' | 'interaction-only';
        callback?: (token: string) => void;
        'error-callback'?: (errorCode?: string) => boolean | void;
        'timeout-callback'?: () => void;
        'expired-callback'?: () => void;
      },
    ) => string;
    execute: (container: string | HTMLElement, options?: Record<string, unknown>) => void;
    reset: (widgetId?: string | HTMLElement) => void;
    remove: (widgetId?: string | HTMLElement) => void;
    getResponse: (widgetId?: string | HTMLElement) => string | undefined;
    isExpired: (widgetId?: string | HTMLElement) => boolean;
  };
  [key: string]: any;
}
