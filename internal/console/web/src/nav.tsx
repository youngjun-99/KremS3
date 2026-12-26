// Minimal history router: the current route in context, navigate(), <Link>.
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useState,
  type AnchorHTMLAttributes,
  type ReactNode,
} from "react";
import { parseRoute, type Route } from "./route";

function current(): Route {
  return parseRoute(window.location.pathname, window.location.search);
}

const NavContext = createContext<{
  route: Route;
  navigate: (path: string, opts?: { replace?: boolean }) => void;
}>(null!);

export function NavProvider({ children }: { children: ReactNode }) {
  const [route, setRoute] = useState<Route>(current);

  useEffect(() => {
    const onPop = () => setRoute(current());
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);

  const navigate = useCallback((path: string, opts?: { replace?: boolean }) => {
    const here = window.location.pathname + window.location.search;
    if (path !== here) {
      if (opts?.replace) window.history.replaceState(null, "", path);
      else window.history.pushState(null, "", path);
    }
    setRoute(current());
  }, []);

  return <NavContext.Provider value={{ route, navigate }}>{children}</NavContext.Provider>;
}

export function useNav() {
  return useContext(NavContext);
}

/** In-app link: plain clicks navigate client-side, modified clicks open normally. */
export function Link({
  href,
  children,
  ...rest
}: AnchorHTMLAttributes<HTMLAnchorElement> & { href: string }) {
  const { navigate } = useNav();
  return (
    <a
      href={href}
      {...rest}
      onClick={(e) => {
        rest.onClick?.(e);
        if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        navigate(href);
      }}
    >
      {children}
    </a>
  );
}
